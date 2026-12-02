package repository

// INIT now serializes its idempotency lookup, cap, reservation and insert in
// one transaction. Artificial UNIQUE-error retries no longer model its design.
import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/apperr"
)

func atomicUploadParams(key string, size int64) CreateUploadSessionParams {
	return CreateUploadSessionParams{
		Filename: "atomic.bin", FileSize: size, MimeType: "application/octet-stream",
		ChunkSize: 1024, TTLSeconds: 3600, EnvironmentID: "atomic-env", RequestID: key,
		StagedPath: "/unused/" + key, ClipExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}
}

func TestAtomicInitConcurrentReplayAtFullQuota(t *testing.T) {
	repo := newTestRepository(t)
	const workers = 32
	start := make(chan struct{})
	ids := make(chan string, workers)
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	var createdCount atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			s, created, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams("same-key", 4096), 4096, 1, nil)
			if err != nil {
				errs <- err
				return
			}
			if created {
				createdCount.Add(1)
			}
			ids <- s.ID
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	close(ids)
	for err := range errs {
		t.Error(err)
	}
	var first string
	for id := range ids {
		if first == "" {
			first = id
		}
		if id != first {
			t.Fatal("same key acquired multiple owners")
		}
	}
	if createdCount.Load() != 1 {
		t.Fatalf("created = %d", createdCount.Load())
	}
	if got := reservedBytes(t, repo); got != 4096 {
		t.Fatalf("reserved = %d", got)
	}
	// Replay wins even when every new allocation gate would refuse it.
	s, created, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams("same-key", 1<<20), 1, 1, errors.New("disk unavailable"))
	if err != nil || created || s == nil || s.ID != first {
		t.Fatalf("replay: %+v %v %v", s, created, err)
	}
}

func TestAtomicInitZeroByteSessionCapAndReconcile(t *testing.T) {
	repo := newTestRepository(t)
	const workers = 24
	start := make(chan struct{})
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, created, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams(fmt.Sprintf("key-%d", i), 0), 0, 1, nil)
			if err == nil && created {
				accepted.Add(1)
				return
			}
			var limit *apperr.StorageError
			if !errors.As(err, &limit) || limit.Code != apperr.StorageCodeSessionLimit {
				t.Errorf("unexpected init error: %v", err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted = %d", accepted.Load())
	}
	if holding, _ := repo.CountUploadSessionsHoldingQuota(); holding != 1 {
		t.Fatalf("holding = %d", holding)
	}
	if current, previous, err := repo.RecomputeUploadQuota(); err != nil || current != 0 || previous != 0 {
		t.Fatalf("reconcile: %d %d %v", current, previous, err)
	}
}

func TestAtomicInitInsertFailureAndDiskRollback(t *testing.T) {
	for _, failure := range []string{"insert", "disk"} {
		t.Run(failure, func(t *testing.T) {
			repo := newTestRepository(t)
			var diskErr error
			if failure == "disk" {
				diskErr = repositoryDiskError()
			} else {
				if _, err := repo.db.Exec(`CREATE TRIGGER fail_init BEFORE INSERT ON upload_sessions BEGIN SELECT RAISE(ABORT, 'injected insert failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams("failure", 512), 1024, 2, diskErr); err == nil {
				t.Fatal("injected failure succeeded")
			}
			if got := reservedBytes(t, repo); got != 0 {
				t.Fatalf("failed transaction leaked %d bytes", got)
			}
			if sessions, _ := repo.ListUploadSessions(); len(sessions) != 0 {
				t.Fatal("failed transaction published a row")
			}
		})
	}
}

func repositoryDiskError() error {
	return &apperr.StorageError{Code: apperr.StorageCodeDisk, Message: "injected disk floor"}
}

func TestAtomicInitExpiredKeyReturnsOwnerForCleanup(t *testing.T) {
	repo := newTestRepository(t)
	p := atomicUploadParams("expired", 17)
	s, _, err := repo.CreateOrGetUploadSessionWithQuota(p, 100, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.SetUploadExpiryForTest(s.ID, 1); err != nil {
		t.Fatal(err)
	}
	_, created, err := repo.CreateOrGetUploadSessionWithQuota(p, 100, 1, nil)
	var unavailable *SessionUnavailableError
	if created || !errors.As(err, &unavailable) || unavailable.Session.ID != s.ID {
		t.Fatalf("expired key: %v %v", created, err)
	}
	if current, _ := repo.GetUploadSession(s.ID); current == nil {
		t.Fatal("repository silently deleted the cleanup owner")
	}
	if got := reservedBytes(t, repo); got != 17 {
		t.Fatalf("expired owner lost reservation: %d", got)
	}
}

func TestAtomicInitAndConcurrentReconcileKeepLedger(t *testing.T) {
	repo := newTestRepository(t)
	const workers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			<-start
			if _, _, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams(fmt.Sprintf("reconcile-%d", i), 128), workers*128, workers, nil); err != nil {
				t.Error(err)
			}
		}(i)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := repo.RecomputeUploadQuota(); err != nil {
				t.Error(err)
			}
		}()
	}
	close(start)
	wg.Wait()
	ledger, expected, err := repo.UploadQuotaDrift()
	if err != nil || ledger != workers*128 || expected != ledger {
		t.Fatalf("ledger=%d expected=%d err=%v", ledger, expected, err)
	}
}
