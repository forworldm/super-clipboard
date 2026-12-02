package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type deadlineProbeWriter struct {
	*httptest.ResponseRecorder
	mu                            sync.Mutex
	deadlines                     []time.Time
	refreshEntered, refreshResume chan struct{}
	refreshOnce                   sync.Once
	onReadDeadline                func(time.Time)
}

func (w *deadlineProbeWriter) SetReadDeadline(deadline time.Time) error {
	if w.refreshEntered != nil && deadline.After(time.Now()) {
		w.refreshOnce.Do(func() {
			close(w.refreshEntered)
			<-w.refreshResume
		})
	}
	if w.onReadDeadline != nil {
		w.onReadDeadline(deadline)
	}
	w.mu.Lock()
	w.deadlines = append(w.deadlines, deadline)
	w.mu.Unlock()
	return nil
}

func (w *deadlineProbeWriter) SetWriteDeadline(time.Time) error { return nil }

type deadlineReadCloser struct {
	read          func([]byte) (int, error)
	reads, closes int
}

func (b *deadlineReadCloser) Read(p []byte) (int, error) {
	b.reads++
	return b.read(p)
}

func (b *deadlineReadCloser) Close() error {
	b.closes++
	return nil
}

type chunkReadTimeout struct{}

func (chunkReadTimeout) Error() string { return "injected socket read timeout" }
func (chunkReadTimeout) Timeout() bool { return true }

func TestChunkCancellationDuringDeadlineRefreshDoesNotStartRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &deadlineProbeWriter{
		ResponseRecorder: httptest.NewRecorder(),
		refreshEntered: make(chan struct{}), refreshResume: make(chan struct{}),
	}
	var resumeOnce sync.Once
	resume := func() { resumeOnce.Do(func() { close(w.refreshResume) }) }
	defer resume()
	raw := &deadlineReadCloser{read: func([]byte) (int, error) {
		return 0, errors.New("read started after cancellation")
	}}
	b := &deadlineBody{
		ctx: ctx, body: raw, controller: http.NewResponseController(w),
		idle: time.Minute, end: time.Now().Add(time.Hour),
	}
	done := make(chan error, 1)
	go func() {
		_, err := b.Read(make([]byte, 1))
		done <- err
	}()
	awaitUploadSignal(t, w.refreshEntered)
	// Force cancellation's immediate deadline to be installed before the
	// in-flight refresh installs its later one. No scheduler timing is needed.
	cancel()
	if err := b.controller.SetReadDeadline(time.Now()); err != nil {
		t.Fatal(err)
	}
	resume()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("refresh lost cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled read did not terminate")
	}
	if raw.reads != 0 {
		t.Fatalf("started %d body reads after cancellation", raw.reads)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.deadlines) == 0 || w.deadlines[len(w.deadlines)-1].After(time.Now()) {
		t.Fatal("refresh postponed cancellation's read deadline")
	}
}

func TestChunkReadDistinguishesTimeoutFromLocalCancellation(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "local cancellation"
		if expired {
			name = "configured timeout"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &deadlineProbeWriter{ResponseRecorder: httptest.NewRecorder()}
			end := time.Now().Add(time.Hour)
			if expired {
				end = time.Now().Add(-time.Second)
			}
			raw := &deadlineReadCloser{read: func([]byte) (int, error) {
				// net/http may cancel the request context after a socket timeout;
				// that secondary cancellation must not replace the read's cause.
				cancel()
				return 0, chunkReadTimeout{}
			}}
			b := &deadlineBody{ctx: ctx, body: raw, controller: http.NewResponseController(w), idle: time.Minute, end: end}
			_, err := b.Read(make([]byte, 1))
			if !isTimeoutError(err) || b.TimedOut() != expired {
				t.Fatalf("timeout classification: expired=%v timedOut=%v err=%v", expired, b.TimedOut(), err)
			}
		})
	}
}

func TestChunkTimeoutDuringDeadlineRefreshKeepsTimeoutCause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &deadlineProbeWriter{
		ResponseRecorder: httptest.NewRecorder(),
		onReadDeadline:   func(time.Time) { cancel() },
	}
	raw := &deadlineReadCloser{read: func([]byte) (int, error) {
		return 0, errors.New("read started on an expired connection")
	}}
	b := &deadlineBody{
		ctx: ctx, body: raw, controller: http.NewResponseController(w),
		idle: time.Minute, end: time.Now().Add(-time.Second),
	}
	_, err := b.Read(make([]byte, 1))
	if !errors.Is(err, context.DeadlineExceeded) || !b.TimedOut() || raw.reads != 0 {
		t.Fatalf("deadline refresh lost timeout cause: %v timedOut=%v reads=%d", err, b.TimedOut(), raw.reads)
	}
}

func TestChunkBodyNormalFinishNeverArmsExpiredReadDeadline(t *testing.T) {
	w := &deadlineProbeWriter{ResponseRecorder: httptest.NewRecorder()}
	raw := &deadlineReadCloser{read: func([]byte) (int, error) { return 0, io.EOF }}
	b, finish := startChunkBody(context.Background(), w, raw, time.Minute, time.Hour)
	if _, err := b.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		finish()
		t.Fatalf("body EOF: %v", err)
	}
	finish()
	if raw.closes != 1 {
		t.Fatalf("normal finish closed body %d times", raw.closes)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, deadline := range w.deadlines {
		if !deadline.IsZero() && !deadline.After(time.Now()) {
			t.Fatalf("normal finish armed an expired deadline: %v", deadline)
		}
	}
}
