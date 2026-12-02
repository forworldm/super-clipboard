package repository

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/models"
)

func completeReadySession(t *testing.T, repo *ClipRepository, key string) *UploadSession {
	t.Helper()
	s, _, err := repo.CreateOrGetUploadSessionWithQuota(atomicUploadParams(key, 512), 0, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkChunkReceived(s.ID, 0, 512); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.TryBeginComplete(s.ID); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAtomicCompleteRollsBackEveryPublishedState(t *testing.T) {
	triggers := map[string]string{
		"after clip insert":           `CREATE TRIGGER fail_complete AFTER INSERT ON clips BEGIN SELECT RAISE(ABORT, 'injected clip insert failure'); END`,
		"before marker":               `CREATE TRIGGER fail_complete BEFORE UPDATE OF status ON upload_sessions WHEN NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected marker failure'); END`,
		"after marker before release": `CREATE TRIGGER fail_complete BEFORE UPDATE OF reserved_bytes ON upload_quota WHEN NEW.reserved_bytes < OLD.reserved_bytes BEGIN SELECT RAISE(ABORT, 'injected quota failure'); END`,
		"after quota release":         `CREATE TRIGGER fail_complete AFTER UPDATE OF reserved_bytes ON upload_quota WHEN NEW.reserved_bytes < OLD.reserved_bytes BEGIN SELECT RAISE(ABORT, 'injected post-release failure'); END`,
	}
	for name, trigger := range triggers {
		t.Run(name, func(t *testing.T) {
			repo := newTestRepository(t)
			s := completeReadySession(t, repo, "complete")
			if _, err := repo.db.Exec(trigger); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.CompleteUploadWithClip(s.ID); err == nil {
				t.Fatal("injected failure committed")
			}
			var count int
			if err := repo.db.QueryRow("SELECT COUNT(*) FROM clips").Scan(&count); err != nil || count != 0 {
				t.Fatalf("clip leaked: %d %v", count, err)
			}
			if used, err := repo.ClipQuotaValue(); err != nil || used != 0 {
				t.Fatalf("stored ledger leaked: %d %v", used, err)
			}
			cur, err := repo.GetUploadSession(s.ID)
			if err != nil || cur == nil || cur.Status != UploadStatusCompleting || cur.ClipID != "" || cur.QuotaReleased {
				t.Fatalf("partial marker: %+v %v", cur, err)
			}
			if got := reservedBytes(t, repo); got != 512 {
				t.Fatalf("reservation lost: %d", got)
			}
			if _, err := repo.db.Exec("DROP TRIGGER fail_complete"); err != nil {
				t.Fatal(err)
			}
			clip, err := repo.CompleteUploadWithClip(s.ID)
			if err != nil {
				t.Fatal(err)
			}
			cur, _ = repo.GetUploadSession(s.ID)
			if cur.Status != UploadStatusCompleted || cur.ClipID != clip.ID || !cur.QuotaReleased {
				t.Fatalf("completion linkage: %+v", cur)
			}
			if got := reservedBytes(t, repo); got != 0 {
				t.Fatalf("completed quota: %d", got)
			}
			if got, _ := repo.ClipQuotaValue(); got != 512 {
				t.Fatalf("stored quota: %d", got)
			}
			if _, err := repo.CompleteUploadWithClip(s.ID); err == nil {
				t.Fatal("second finalization created a duplicate")
			}
		})
	}
}

func TestPrepareReceiptInvalidationFailureKeepsOldReceipt(t *testing.T) {
	repo := newTestRepository(t)
	s, err := repo.CreateUploadSession(atomicUploadParams("prepare-failure", 512))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkChunkReceived(s.ID, 0, 512); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.db.Exec(`CREATE TRIGGER fail_invalidation BEFORE DELETE ON upload_chunks BEGIN SELECT RAISE(ABORT, 'injected receipt delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := repo.PrepareChunkWrite(s.ID, 0, 512); err == nil {
		t.Fatal("failed invalidation allowed overwrite")
	}
	if count, _ := repo.CountReceivedChunks(s.ID); count != 1 {
		t.Fatal("rollback lost original receipt")
	}
}

func TestRecoveryDoesNotGuessMismatchedClipOwner(t *testing.T) {
	repo := newTestRepository(t)
	s := completeReadySession(t, repo, "mismatch")
	if _, err := repo.FailComplete(s.ID); err != nil {
		t.Fatal(err)
	}
	clip, err := repo.CreateClip(CreateClipParams{ClipType: models.ClipTypeFile, ExpiresAtMs: s.ClipExpiresAt, EnvironmentID: s.EnvironmentID,
		StoredFile: &models.StoredFile{Name: "different-original.bin", Path: s.StagedPath, Size: s.FileSize, Mime: s.MimeType}})
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := repo.ResetStuckCompleting()
	if err != nil || len(recovered) != 1 || !recovered[0].Conflict {
		t.Fatalf("mismatched recovery: %+v %v", recovered, err)
	}
	current, _ := repo.GetUploadSession(s.ID)
	if current.Status != UploadStatusCompleting || current.ClipID != "" || current.QuotaReleased {
		t.Fatalf("mismatch incorrectly adopted: %+v", current)
	}
	if kept, _ := repo.GetClip(clip.ID); kept == nil {
		t.Fatal("mismatched clip was deleted")
	}
}

func TestPrepareChunkWriteInvalidatesAndRejectsTerminalStates(t *testing.T) {
	repo := newTestRepository(t)
	p := atomicUploadParams("prepare", 512)
	s, err := repo.CreateUploadSession(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkChunkReceived(s.ID, 0, 512); err != nil {
		t.Fatal(err)
	}
	if err := repo.PrepareChunkWrite(s.ID, 0, 511); err == nil {
		t.Fatal("wrong geometry accepted")
	}
	if count, _ := repo.CountReceivedChunks(s.ID); count != 1 {
		t.Fatal("invalid request removed a valid receipt")
	}
	if err := repo.PrepareChunkWrite(s.ID, 0, 512); err != nil {
		t.Fatal(err)
	}
	if count, _ := repo.CountReceivedChunks(s.ID); count != 0 {
		t.Fatal("old receipt survived prepare")
	}
	if _, _, err := repo.TryBeginComplete(s.ID); err == nil {
		t.Fatal("invalidated receipt completed")
	}
	if err := repo.MarkChunkReceived(s.ID, 0, 512); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.TryBeginComplete(s.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.MarkChunkReceived(s.ID, 0, 512); !errors.Is(err, ErrUploadAlreadyCompleted) {
		t.Fatalf("completing accepted receipt: %v", err)
	}
	if err := repo.PrepareChunkWrite(s.ID, 0, 512); !errors.Is(err, ErrUploadAlreadyCompleted) {
		t.Fatalf("completing accepted prepare: %v", err)
	}
}

func TestReleaseCorruptLedgerRollsBackSessionFlag(t *testing.T) {
	repo := newTestRepository(t)
	s, err := repo.CreateUploadSession(atomicUploadParams("corrupt", 512))
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.ForceUploadQuotaForTest(0); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AbortUploadSession(s.ID); err == nil {
		t.Fatal("corrupt ledger silently accepted release")
	}
	cur, _ := repo.GetUploadSession(s.ID)
	if cur == nil || cur.QuotaReleased {
		t.Fatalf("failed release lost ownership: %+v", cur)
	}
	if _, _, err := repo.RecomputeUploadQuota(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AbortUploadSession(s.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverLegacySplitCompleteAndProtectAmbiguousFiles(t *testing.T) {
	for _, state := range []string{UploadStatusActive, UploadStatusCompleting} {
		for _, ambiguous := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/ambiguous=%v", state, ambiguous), func(t *testing.T) {
				repo := newTestRepository(t)
				s := completeReadySession(t, repo, "legacy")
				if state == UploadStatusActive {
					if _, err := repo.FailComplete(s.ID); err != nil {
						t.Fatal(err)
					}
				}
				params := CreateClipParams{ClipType: models.ClipTypeFile, ExpiresAtMs: s.ClipExpiresAt,
					EnvironmentID: s.EnvironmentID, StoredFile: &models.StoredFile{Name: s.Filename, Size: s.FileSize, Mime: s.MimeType, Path: s.StagedPath}}
				clip, err := repo.CreateClip(params)
				if err != nil {
					t.Fatal(err)
				}
				if ambiguous {
					if _, err := repo.CreateClip(params); err != nil {
						t.Fatal(err)
					}
				}
				recovered, err := repo.ResetStuckCompleting()
				if err != nil || len(recovered) != 1 {
					t.Fatalf("recovery: %+v %v", recovered, err)
				}
				cur, _ := repo.GetUploadSession(s.ID)
				if ambiguous {
					if !recovered[0].Conflict || cur.Status != UploadStatusCompleting || cur.QuotaReleased {
						t.Fatalf("ambiguous owner not frozen: %+v", cur)
					}
				} else if cur.Status != UploadStatusCompleted || cur.ClipID != clip.ID || !cur.QuotaReleased {
					t.Fatalf("legacy delivery not linked: %+v", cur)
				}
				if owned, err := repo.IsFileReferenced(s.StagedPath); err != nil || !owned {
					t.Fatalf("file protection lost: %v %v", owned, err)
				}
			})
		}
	}
}

func TestDownloadClaimDoesNotOversubscribe(t *testing.T) {
	repo := newTestRepository(t)
	limit := 1
	clip := createTextClip(t, repo, time.Now().Add(time.Hour), "claim-owner", &limit)
	start := make(chan struct{})
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			updated, reached, err := repo.IncrementDownloads(clip.ID, "claim-owner")
			if err != nil {
				t.Error(err)
				return
			}
			if updated != nil {
				accepted.Add(1)
				if !reached || updated.DownloadCount != 1 {
					t.Errorf("bad final claim: %+v", updated)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("accepted claims: %d", accepted.Load())
	}
	stored, _ := repo.GetClip(clip.ID)
	if stored.DownloadCount != 1 {
		t.Fatalf("stored count = %d", stored.DownloadCount)
	}
	if _, err := repo.db.Exec("UPDATE clips SET download_count = 0, expires_at = ? WHERE id = ?", nowUnix(), clip.ID); err != nil {
		t.Fatal(err)
	}
	if updated, _, err := repo.IncrementDownloads(clip.ID, "claim-owner"); err != nil || updated != nil {
		t.Fatalf("expired claim accepted: %+v %v", updated, err)
	}
}
