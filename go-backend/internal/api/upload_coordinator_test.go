package api

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUploadCoordinatorCancellationAndReclamation(t *testing.T) {
	var locks keyedLocks
	ctx, cancel := context.WithCancel(context.Background())
	release, err := locks.acquire(ctx, "session:a", false, false, cancel)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		unlock, err := locks.acquire(context.Background(), "session:a", true, true, nil)
		if err == nil {
			unlock()
		}
		done <- err
	}()
	select {

	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("exclusive cancellation did not wake reader")
	}
	release()
	select {

	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}

	case <-time.After(5 * time.Second):
		t.Fatal("exclusive waiter did not finish")
	}
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if len(locks.entries) != 0 {
		t.Fatalf("coordinator entries leaked: %d", len(locks.entries))
	}
}

func TestUploadCoordinatorCancelledWaiter(t *testing.T) {
	var locks keyedLocks
	unlock, err := locks.acquire(context.Background(), "session:a", true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := locks.acquire(ctx, "session:a", false, false, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
	unlock()
	if len(locks.entries) != 0 {
		t.Fatalf("waiter leaked an entry: %d", len(locks.entries))
	}
}

func TestUploadCoordinatorDifferentReadersAndKeys(t *testing.T) {
	var locks keyedLocks
	first, err := locks.acquire(context.Background(), "session:a", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := locks.acquire(context.Background(), "session:a", false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	other, err := locks.acquire(context.Background(), "session:b", true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	other()
}

func TestUploadAdmissionGlobalLimitAndReclamation(t *testing.T) {
	var admission uploadAdmission
	a, ok := admission.enter("a", 2, 1)
	if !ok {
		t.Fatal("first slot refused")
	}
	b, ok := admission.enter("b", 2, 1)
	if !ok {
		t.Fatal("second slot refused")
	}
	if _, ok := admission.enter("c", 2, 1); ok {
		t.Fatal("global cap exceeded")
	}
	a()
	c, ok := admission.enter("c", 2, 1)
	if !ok {
		t.Fatal("released slot not reusable")
	}
	b()
	c()
	if admission.total != 0 || len(admission.bySession) != 0 {
		t.Fatal("admission entries leaked")
	}
}
