package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"sync"
	"time"
)

// keyedLocks counts holders AND waiters. Entries cannot be replaced while a
// waiter still refers to them. Writers have priority, and all waits cancel.
// Order: session -> chunk/path -> repository transaction; never upgrade a lock.
type keyedLocks struct {
	mu      sync.Mutex
	entries map[string]*keyedLock
}

type keyedLock struct {
	changed                chan struct{}
	refs, readers, writers int
	writer                 bool
	next                   uint64
	cancels                map[uint64]context.CancelFunc
}

func (k *keyedLocks) acquire(ctx context.Context, key string, exclusive, cancelReaders bool, cancel context.CancelFunc) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*keyedLock)
	}
	e := k.entries[key]
	if e == nil {
		e = &keyedLock{changed: make(chan struct{}), cancels: make(map[uint64]context.CancelFunc)}
		k.entries[key] = e
	}
	e.refs++
	if exclusive {
		e.writers++
		close(e.changed)
		e.changed = make(chan struct{})
		if cancelReaders {
			for _, stop := range e.cancels {
				stop()
			}
		}
	}
	wake := func() {
		close(e.changed)
		e.changed = make(chan struct{})
		if e.refs == 0 {
			delete(k.entries, key)
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			e.refs--
			if exclusive {
				e.writers--
			}
			wake()
			k.mu.Unlock()
			return nil, err
		}
		if !e.writer && ((exclusive && e.readers == 0) || (!exclusive && e.writers == 0)) {
			break
		}
		changed := e.changed
		k.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		k.mu.Lock()
	}
	e.next++
	id := e.next
	if exclusive {
		e.writers--
		e.writer = true
	} else {
		e.readers++
		if cancel != nil {
			e.cancels[id] = cancel
		}
	}
	k.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			k.mu.Lock()
			e.refs--
			if exclusive {
				e.writer = false
			} else {
				e.readers--
				delete(e.cancels, id)
			}
			wake()
			k.mu.Unlock()
		})
	}, nil
}

func pathKey(path string) string {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return "path:" + filepath.Clean(path)
}

// Admission is non-blocking: there is no unbounded queue of bodies, buffers or
// per-session locks. Even requests waiting on a lifecycle lock consume a slot.
type uploadAdmission struct {
	mu        sync.Mutex
	total     int
	bySession map[string]int
}

func (a *uploadAdmission) enter(id string, global, session int) (func(), bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.total >= global || a.bySession[id] >= session {
		return nil, false
	}
	if a.bySession == nil {
		a.bySession = make(map[string]int)
	}
	a.total++
	a.bySession[id]++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.total--
		a.bySession[id]--
		if a.bySession[id] == 0 {
			delete(a.bySession, id)
		}
	}, true
}

// deadlineBody refreshes the real socket deadline for each read. The fixed
// total deadline also bounds a client that keeps sending one byte at a time.
type deadlineBody struct {
	ctx        context.Context
	body       io.ReadCloser
	controller *http.ResponseController
	idle       time.Duration
	end        time.Time
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	next := time.Now().Add(b.idle)
	if b.end.Before(next) {
		next = b.end
	}
	if err := b.controller.SetReadDeadline(next); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return b.body.Read(p)
}

func (b *deadlineBody) Close() error {
	return b.body.Close()
}

// startChunkBody installs a deadline before any lifecycle wait. Cancellation
// interrupts a blocked socket read, then closes the body (also useful for pipe
// readers in tests). Stop joins the watcher before clearing the deadline, so a
// late cancellation cannot poison the next keep-alive request.
func startChunkBody(ctx context.Context, w http.ResponseWriter, body io.ReadCloser, idle, total time.Duration) (*deadlineBody, func()) {
	controller := http.NewResponseController(w)
	b := &deadlineBody{ctx: ctx, body: body, controller: controller, idle: idle, end: time.Now().Add(total)}
	first := time.Now().Add(idle)
	if b.end.Before(first) {
		first = b.end
	}
	_ = controller.SetReadDeadline(first)
	// Leave a bounded grace period to render timeout/cancellation errors.
	_ = controller.SetWriteDeadline(b.end.Add(time.Second))
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
			_ = controller.SetReadDeadline(time.Now())
			_ = controller.SetWriteDeadline(time.Now().Add(time.Second))
			_ = body.Close()
		case <-stop:
		}
	}()
	return b, func() {
		_ = controller.SetReadDeadline(time.Now())
		_ = body.Close()
		close(stop)
		<-done
		_ = controller.SetReadDeadline(time.Time{})
		_ = controller.SetWriteDeadline(time.Time{})
	}
}
