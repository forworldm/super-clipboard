package repository

import (
	"errors"
	"testing"
)

func TestSharedUploadPathRejectsMutationAndPublication(t *testing.T) {
	for _, operation := range []string{"prepare", "receipt", "begin", "publish"} {
		t.Run(operation, func(t *testing.T) {
			repo := newTestRepository(t)
			first, err := repo.CreateUploadSession(atomicUploadParams("first", 512))
			if err != nil {
				t.Fatal(err)
			}
			if err := repo.MarkChunkReceived(first.ID, 0, 512); err != nil {
				t.Fatal(err)
			}
			if operation == "publish" {
				if _, _, err := repo.TryBeginComplete(first.ID); err != nil {
					t.Fatal(err)
				}
			}
			secondParams := atomicUploadParams("second", 512)
			secondParams.StagedPath = first.StagedPath
			if _, err := repo.CreateUploadSession(secondParams); err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "prepare":
				err = repo.PrepareChunkWrite(first.ID, 0, 512)
			case "receipt":
				err = repo.MarkChunkReceived(first.ID, 0, 512)
			case "begin":
				_, _, err = repo.TryBeginComplete(first.ID)
			case "publish":
				_, err = repo.CompleteUploadWithClip(first.ID)
			}
			if !errors.Is(err, ErrUploadFileShared) {
				t.Fatalf("shared path accepted by %s: %v", operation, err)
			}
			if count, err := repo.CountReceivedChunks(first.ID); err != nil || count != 1 {
				t.Fatalf("rejected operation changed receipts: %d %v", count, err)
			}
			if clips, err := repo.ListClips(first.EnvironmentID); err != nil || len(clips) != 0 {
				t.Fatalf("shared path was published: %+v %v", clips, err)
			}
			if used, err := repo.ClipQuotaValue(); err != nil || used != 0 {
				t.Fatalf("rejected publication charged stored quota: %d %v", used, err)
			}
			assertLedgerInvariant(t, repo, 1024, "shared path rejected")
		})
	}
}

func TestRecoveryQuarantinesSharedUploadsWithoutClip(t *testing.T) {
	for _, state := range []string{UploadStatusActive, UploadStatusCompleting} {
		t.Run(state, func(t *testing.T) {
			repo := newTestRepository(t)
			first, err := repo.CreateUploadSession(atomicUploadParams("first", 512))
			if err != nil {
				t.Fatal(err)
			}
			secondParams := atomicUploadParams("second", 512)
			secondParams.StagedPath = first.StagedPath
			second, err := repo.CreateUploadSession(secondParams)
			if err != nil {
				t.Fatal(err)
			}
			// Model receipts written by the old collision-prone implementation.
			// New receipt writes must reject this ownership conflict themselves.
			for _, id := range []string{first.ID, second.ID} {
				if _, err := repo.db.Exec("UPDATE upload_sessions SET status = ? WHERE id = ?", state, id); err != nil {
					t.Fatal(err)
				}
				if _, err := repo.db.Exec("INSERT INTO upload_chunks (upload_id, chunk_index, size, received_at) VALUES (?, 0, 512, ?)", id, nowUnix()); err != nil {
					t.Fatal(err)
				}
			}
			for pass := 0; pass < 2; pass++ {
				recovered, err := repo.ResetStuckCompleting()
				if err != nil || len(recovered) != 2 {
					t.Fatalf("recovery pass %d: %+v %v", pass, recovered, err)
				}
				for _, entry := range recovered {
					if !entry.Conflict || entry.RecoveredClipID != "" {
						t.Fatalf("ambiguous ownership adopted: %+v", entry)
					}
					current, err := repo.GetUploadSession(entry.UploadID)
					if err != nil || current == nil || current.Status != UploadStatusCompleting || current.QuotaReleased {
						t.Fatalf("conflict not quarantined: %+v %v", current, err)
					}
					if count, err := repo.CountReceivedChunks(entry.UploadID); err != nil || count != 0 {
						t.Fatalf("untrustworthy receipts survived: %d %v", count, err)
					}
				}
				assertLedgerInvariant(t, repo, 1024, "quarantined reservations")
			}
			settings := repo.Settings()
			if err := repo.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewClipRepository(settings)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reopened.Close() })
			repo = reopened
			// Once the other reference expires, restart recovery may make the
			// survivor resumable, but must require a complete byte retransmission.
			expireAndAge(t, repo, second.ID, 600, CompletingPurgeGraceSeconds+60)
			if victims, err := repo.PurgeExpiredUploads(nowUnix()); err != nil || len(victims) != 1 {
				t.Fatalf("expire one owner: %+v %v", victims, err)
			}
			if _, err := repo.ResetStuckCompleting(); err != nil {
				t.Fatal(err)
			}
			current, err := repo.GetUploadSession(first.ID)
			if err != nil || current == nil || current.Status != UploadStatusActive {
				t.Fatalf("unique owner did not become resumable: %+v %v", current, err)
			}
			_, _, err = repo.TryBeginComplete(first.ID)
			var missing *MissingChunksError
			if !errors.As(err, &missing) || len(missing.Missing) != 1 || missing.Missing[0] != 0 {
				t.Fatalf("stale receipts allowed publication: %v", err)
			}
			assertLedgerInvariant(t, repo, 512, "surviving reservation")
		})
	}
}
