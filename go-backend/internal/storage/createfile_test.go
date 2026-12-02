package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExclusiveCreateNeverTruncatesOrDeletesCollision(t *testing.T) {
	dir := t.TempDir()
	when := time.Date(2026, 12, 2, 1, 2, 3, 4000, time.UTC)
	_, first := FinalStoragePathAt(dir, "first.bin", "", when)
	_, second := FinalStoragePathAt(dir, "another.bin", "", when)
	if first != second {
		t.Fatal("fixture must collide on suffix and timestamp")
	}
	data := []byte("owned bytes")
	if err := CreateDataFile(first, data); err != nil {
		t.Fatal(err)
	}
	for _, create := range []func() error{
		func() error {
			return CreateUploadFile(second, 1<<20)
		},
		func() error {
			return CreateDataFile(second, []byte("replacement"))
		},
	} {
		if err := create(); !errors.Is(err, os.ErrExist) {
			t.Fatalf("collision error: %v", err)
		}
		got, err := os.ReadFile(first)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("collision damaged owner: %q %v", got, err)
		}
	}
}

func TestExclusiveCreateConcurrentOwners(t *testing.T) {
	path := filepath.Join(t.TempDir(), "same.bin")
	start := make(chan struct{})
	var wg sync.WaitGroup
	var owners atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := CreateUploadFile(path, 32)
			if err == nil {
				owners.Add(1)
			} else if !errors.Is(err, os.ErrExist) {
				t.Errorf("create: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if owners.Load() != 1 {
		t.Fatalf("owners = %d", owners.Load())
	}
}

func TestExclusiveCreateRejectsOversizedSuffix(t *testing.T) {
	dir := t.TempDir()
	_, path := FinalStoragePath(dir, "file."+strings.Repeat("x", 250), "")
	if err := CreateUploadFile(path, 1); !errors.Is(err, ErrStorageNameTooLong) {
		t.Fatalf("long name: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("invalid name left artifacts: %v %v", entries, err)
	}
}

func TestStoreDataURLCollisionRetriesAreBounded(t *testing.T) {
	dir := t.TempDir()
	var attempts, releases int
	_, release, err := StoreDataURLGuarded(dir, "collision.bin", "data:application/octet-stream;base64,YQ==", func(path string) (func(), error) {
		attempts++
		if err := os.WriteFile(path, []byte("existing"), 0o644); err != nil {
			return nil, err
		}
		return func() {
			releases++
		}, nil
	})
	if !errors.Is(err, ErrFileCollision) || release != nil || attempts != FileCreateAttempts || releases != attempts {
		t.Fatalf("retry outcome: %v attempts=%d releases=%d", err, attempts, releases)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		got, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil || string(got) != "existing" {
			t.Fatalf("collision owner modified: %q %v", got, err)
		}
	}
}
