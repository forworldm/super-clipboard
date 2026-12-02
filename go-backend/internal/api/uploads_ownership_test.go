package api

import (
	"bytes"
	"net/http"
	"os"
	"testing"

	"github.com/pixia1234/super-clipboard/backend/internal/repository"
)

func TestSharedUploadPathCannotBeWrittenRebuiltOrPublished(t *testing.T) {
	for _, operation := range []string{"write", "rebuild", "complete"} {
		t.Run(operation, func(t *testing.T) {
			app := newTestApp(t, smallChunkSettings())
			data := deterministicBytes(512)
			id := initUpload(t, app, "shared.bin", 512, "application/octet-stream", "shared-owner")["uploadId"].(string)
			requireStatus(t, putChunk(t, app, id, 0, data), http.StatusOK)
			first, err := app.Repo.GetUploadSession(id)
			if err != nil || first == nil {
				t.Fatalf("load first owner: %+v %v", first, err)
			}
			otherSize := int64(512)
			if operation == "rebuild" {
				otherSize = 1024
			}
			second, err := app.Repo.CreateUploadSession(repository.CreateUploadSessionParams{
				Filename: "other.bin", FileSize: otherSize, MimeType: first.MimeType,
				EnvironmentID: "other-owner", StagedPath: first.StagedPath,
				ClipExpiresAt: futureTimestamp(1),
			})
			if err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "write":
				requireStatus(t, putChunk(t, app, first.ID, 0, bytes.Repeat([]byte{0xff}, 512)), http.StatusConflict)
			case "rebuild":
				requireStatus(t, putChunk(t, app, second.ID, 0, make([]byte, otherSize)), http.StatusConflict)
				requireStatus(t, completeUpload(t, app, second.ID, nil), http.StatusConflict)
			case "complete":
				requireStatus(t, completeUpload(t, app, first.ID, nil), http.StatusConflict)
			}
			if got, err := os.ReadFile(first.StagedPath); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("shared container changed: %v", err)
			}
			if count, err := app.Repo.CountReceivedChunks(first.ID); err != nil || count != 1 {
				t.Fatalf("rejected request changed first owner's receipts: %d %v", count, err)
			}
			if clips, err := app.Repo.ListClips(first.EnvironmentID); err != nil || len(clips) != 0 {
				t.Fatalf("ambiguous file was published: %+v %v", clips, err)
			}
			if err := app.ReconcileUploadsOnStartup(); err != nil {
				t.Fatal(err)
			}
			for _, owner := range []*repository.UploadSession{first, second} {
				if count, err := app.Repo.CountReceivedChunks(owner.ID); err != nil || count != 0 {
					t.Fatalf("recovery kept ambiguous receipts: %d %v", count, err)
				}
				requireStatus(t, putChunk(t, app, owner.ID, 0, make([]byte, owner.FileSize)), http.StatusConflict)
				requireStatus(t, completeUpload(t, app, owner.ID, nil), http.StatusConflict)
			}
			if got, err := os.ReadFile(first.StagedPath); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("recovery damaged shared bytes: %v", err)
			}
		})
	}
}
