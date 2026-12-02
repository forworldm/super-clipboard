package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/config"
	"github.com/pixia1234/super-clipboard/backend/internal/models"
	"github.com/pixia1234/super-clipboard/backend/internal/repository"
	"github.com/pixia1234/super-clipboard/backend/internal/storage"
)

type controlledChunkBody struct {
	reader                  io.Reader
	entered, resume, closed chan struct{}
	readOnce, closeOnce     sync.Once
}

type blockedProgressWriter struct {
	*httptest.ResponseRecorder
	entered, resume chan struct{}
	once            sync.Once
}

func (w *blockedProgressWriter) Write(data []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.resume
	})
	return w.ResponseRecorder.Write(data)
}

func TestCompleteDoesNotWaitForProgressResponse(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	data := deterministicBytes(4096)
	id := initUpload(t, app, "response.bin", 4096, "application/octet-stream", "response-env")["uploadId"].(string)
	w := &blockedProgressWriter{ResponseRecorder: httptest.NewRecorder(), entered: make(chan struct{}), resume: make(chan struct{})}
	var once sync.Once
	unblock := func() {
		once.Do(func() {
			close(w.resume)
		})
	}
	defer unblock()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		app.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/api/uploads/"+id+"/chunks/0", bytes.NewReader(data)))
	}()
	awaitUploadSignal(t, w.entered)
	completed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		completed <- completeUpload(t, app, id, nil)
	}()
	done := awaitUploadResponse(t, completed)
	requireStatus(t, done, http.StatusCreated)
	clipID := decode(t, done)["id"].(string)
	file := do(t, app, http.MethodGet, "/api/clips/"+clipID+"/file?environmentId=response-env", nil)
	requireStatus(t, file, http.StatusOK)
	if !bytes.Equal(file.Body.Bytes(), data) {
		t.Fatal("published file changed while responding")
	}
	unblock()
	awaitUploadSignal(t, returned)
}

func controlledChunk(data []byte) *controlledChunkBody {
	return &controlledChunkBody{reader: bytes.NewReader(data), entered: make(chan struct{}), resume: make(chan struct{}), closed: make(chan struct{})}
}

func (b *controlledChunkBody) Read(p []byte) (int, error) {
	b.readOnce.Do(func() {
		close(b.entered)
		select {

		case <-b.resume:
		case <-b.closed:
		}
	})
	select {

	case <-b.closed:
		return 0, context.Canceled

	default:
	}
	return b.reader.Read(p)
}

func (b *controlledChunkBody) Close() error {
	b.closeOnce.Do(func() {
		close(b.closed)
	})
	return nil
}

func serveChunkBody(app *App, id string, index int, body io.ReadCloser, length int64, query string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/uploads/%s/chunks/%d%s", id, index, query), body)
		req.ContentLength = length
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		done <- rec
	}()
	return done
}

func awaitUploadResponse(t *testing.T, done <-chan *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	select {

	case response := <-done:
		return response

	case <-time.After(5 * time.Second):
		t.Fatal("upload operation did not terminate")
		return nil
	}
}

func awaitUploadSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {

	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not reach barrier")
	}
}

func awaitUploadWriter(t *testing.T, locks *keyedLocks, key string) {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		locks.mu.Lock()
		entry := locks.entries[key]
		if entry == nil {
			locks.mu.Unlock()
			t.Fatal("expected lock holder at barrier")
		}
		if entry.writers > 0 {
			locks.mu.Unlock()
			return
		}
		changed := entry.changed
		locks.mu.Unlock()
		select {

		case <-changed:
		case <-deadline.C:
			t.Fatal("exclusive operation never queued")
		}
	}
}

func TestRetransmitWithExistingReceiptBlocksComplete(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	before, after := bytes.Repeat([]byte{0x11}, 128<<10), bytes.Repeat([]byte{0x99}, 128<<10)
	// One large chunk lets multiple WriteAt calls participate in this fixture.
	app.Settings.UploadChunkSizeBytes = 128 << 10
	id := initUpload(t, app, "rewrite.bin", int64(len(before)), "application/octet-stream", "rewrite-env")["uploadId"].(string)
	requireStatus(t, putChunk(t, app, id, 0, before), http.StatusOK)
	body := controlledChunk(after)
	defer body.Close()
	put := serveChunkBody(app, id, 0, body, int64(len(after)), "")
	awaitUploadSignal(t, body.entered)
	if count, _ := app.Repo.CountReceivedChunks(id); count != 0 {
		t.Fatal("old receipt still valid after overwrite started")
	}
	completed := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		completed <- completeUpload(t, app, id, nil)
	}()
	awaitUploadWriter(t, &app.uploadLocks, "session:"+id)
	select {

	case <-completed:
		t.Fatal("COMPLETE published a file while PUT could still write")

	default:
	}
	close(body.resume)
	requireStatus(t, awaitUploadResponse(t, put), http.StatusOK)
	done := awaitUploadResponse(t, completed)
	requireStatus(t, done, http.StatusCreated)
	clipID := decode(t, done)["id"].(string)
	file := do(t, app, http.MethodGet, "/api/clips/"+clipID+"/file?environmentId=rewrite-env", nil)
	requireStatus(t, file, http.StatusOK)
	if !bytes.Equal(file.Body.Bytes(), after) {
		t.Fatal("published bytes do not match completed rewrite")
	}
}

func TestSameChunkSerializesButDifferentChunksProgress(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	size := 64 << 10
	id := initUpload(t, app, "parallel.bin", int64(2*size), "application/octet-stream", "parallel-env")["uploadId"].(string)
	first := controlledChunk(bytes.Repeat([]byte{1}, size))
	defer first.Close()
	putFirst := serveChunkBody(app, id, 0, first, int64(size), "")
	awaitUploadSignal(t, first.entered)
	progress := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		progress <- getUpload(t, app, id)
	}()
	requireStatus(t, awaitUploadResponse(t, progress), http.StatusOK)
	second := serveChunkBody(app, id, 0, io.NopCloser(bytes.NewReader(bytes.Repeat([]byte{2}, size))), int64(size), "")
	awaitUploadWriter(t, &app.uploadLocks, "chunk:"+id+"/0")
	// A distinct index must finish despite both same-index contenders.
	requireStatus(t, putChunk(t, app, id, 1, bytes.Repeat([]byte{3}, size)), http.StatusOK)
	close(first.resume)
	requireStatus(t, awaitUploadResponse(t, putFirst), http.StatusOK)
	requireStatus(t, awaitUploadResponse(t, second), http.StatusOK)
	got, err := os.ReadFile(sessionPath(t, app, id))
	want := append(bytes.Repeat([]byte{2}, size), bytes.Repeat([]byte{3}, size)...)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("overlapping writes mixed bytes: %v", err)
	}
}

type failedChunkReader struct {
	prefix []byte
}

func (r *failedChunkReader) Read(p []byte) (int, error) {
	if len(r.prefix) == 0 {
		return 0, errors.New("injected read failure")
	}
	n := copy(p, r.prefix)
	r.prefix = r.prefix[n:]
	return n, nil
}

func TestFailedOverwriteAlwaysLeavesMissingReceipt(t *testing.T) {
	for _, failure := range []string{"short", "overflow", "read", "write", "sync"} {
		t.Run(failure, func(t *testing.T) {
			app := newTestApp(t, smallChunkSettings())
			data := bytes.Repeat([]byte{0x55}, 4096)
			id := initUpload(t, app, "failed.bin", 4096, "application/octet-stream", "failed-env")["uploadId"].(string)
			requireStatus(t, putChunk(t, app, id, 0, data), http.StatusOK)
			var reader io.Reader = bytes.NewReader(data)
			status := http.StatusInternalServerError
			switch failure {
			case "short":
				reader = bytes.NewReader(data[:512])
				status = http.StatusBadRequest
			case "overflow":
				reader = bytes.NewReader(append(append([]byte{}, data...), 1))
				status = http.StatusRequestEntityTooLarge
			case "read":
				reader = &failedChunkReader{prefix: data[:512]}
			case "write", "sync":
				app.writeChunkFn = func(path string, offset, expected int64, r io.Reader) (int64, error) {
					if failure == "sync" {
						n, err := storage.WriteChunkRange(path, offset, expected, r)
						if err != nil {
							return n, err
						}
						return n, errors.New("injected sync failure")
					}
					f, err := os.OpenFile(path, os.O_WRONLY, 0)
					if err != nil {
						return 0, err
					}
					defer f.Close()
					n, err := f.WriteAt(bytes.Repeat([]byte{0xab}, 128), offset)
					if err != nil {
						return int64(n), err
					}
					return int64(n), errors.New("injected partial write")
				}
			}
			rec := awaitUploadResponse(t, serveChunkBody(app, id, 0, io.NopCloser(reader), -1, ""))
			requireStatus(t, rec, status)
			info := decode(t, getUpload(t, app, id))
			if info["receivedCount"] != float64(0) {
				t.Fatalf("failed overwrite advertised progress: %v", info)
			}
			requireStatus(t, completeUpload(t, app, id, nil), http.StatusBadRequest)
			app.writeChunkFn = nil
			requireStatus(t, putChunk(t, app, id, 0, data), http.StatusOK)
			requireStatus(t, completeUpload(t, app, id, nil), http.StatusCreated)
		})
	}
}

func TestAbortAndExpiryCancelBlockedChunkAndReleaseResources(t *testing.T) {
	for _, operation := range []string{"abort", "expiry"} {
		t.Run(operation, func(t *testing.T) {
			app := newTestApp(t, smallChunkSettings())
			id := initUpload(t, app, "cancel.bin", 4096, "application/octet-stream", "cancel-env")["uploadId"].(string)
			path := sessionPath(t, app, id)
			body := controlledChunk(bytes.Repeat([]byte{1}, 4096))
			defer body.Close()
			put := serveChunkBody(app, id, 0, body, 4096, "")
			awaitUploadSignal(t, body.entered)
			if operation == "abort" {
				deleted := make(chan *httptest.ResponseRecorder, 1)
				go func() {
					deleted <- do(t, app, http.MethodDelete, "/api/uploads/"+id, nil)
				}()
				requireStatus(t, awaitUploadResponse(t, deleted), http.StatusOK)
			} else {
				if err := app.Repo.SetUploadExpiryForTest(id, 1); err != nil {
					t.Fatal(err)
				}
				purged := make(chan struct{})
				go func() {
					app.purgeExpiredUploadsPeriodic()
					close(purged)
				}()
				awaitUploadSignal(t, purged)
			}
			requireStatus(t, awaitUploadResponse(t, put), http.StatusConflict)
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("cancelled file survived: %v", err)
			}
			if s, _ := app.Repo.GetUploadSession(id); s != nil {
				t.Fatal("cancelled row survived")
			}
			app.chunkAdmission.mu.Lock()
			total := app.chunkAdmission.total
			app.chunkAdmission.mu.Unlock()
			app.uploadLocks.mu.Lock()
			entries := len(app.uploadLocks.entries)
			app.uploadLocks.mu.Unlock()
			if total != 0 || entries != 0 {
				t.Fatalf("resources leaked: admitted=%d locks=%d", total, entries)
			}
		})
	}
}

func TestChunkAdmissionIsBoundedAndPerSession(t *testing.T) {
	app := newTestApp(t, func(s *config.Settings) {
		smallChunkSettings()(s)
		s.MaxInflightChunks = 2
		s.MaxInflightChunksPerUpload = 1
	})
	first := initUpload(t, app, "first.bin", 512, "application/octet-stream", "limit-env")["uploadId"].(string)
	other := initUpload(t, app, "other.bin", 512, "application/octet-stream", "limit-env")["uploadId"].(string)
	body := controlledChunk(make([]byte, 512))
	defer body.Close()
	put := serveChunkBody(app, first, 0, body, 512, "")
	awaitUploadSignal(t, body.entered)
	limited := putChunk(t, app, first, 0, make([]byte, 512))
	requireStatus(t, limited, http.StatusTooManyRequests)
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("admission refusal needs retry guidance")
	}
	requireStatus(t, putChunk(t, app, other, 0, make([]byte, 512)), http.StatusOK)
	close(body.resume)
	requireStatus(t, awaitUploadResponse(t, put), http.StatusOK)
	requireStatus(t, putChunk(t, app, first, 0, make([]byte, 512)), http.StatusOK)
}

func TestSummaryProgressIsOptInAndResumable(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	id := initUpload(t, app, "summary.bin", 128<<10, "application/octet-stream", "summary-env")["uploadId"].(string)
	for _, index := range []int{1, 1, 0} {
		response := awaitUploadResponse(t, serveChunkBody(app, id, index, io.NopCloser(bytes.NewReader(make([]byte, 64<<10))), 64<<10, "?progress=summary"))
		requireStatus(t, response, http.StatusOK)
		body := decode(t, response)
		if body["progress"] != "summary" {
			t.Fatalf("missing summary discriminator: %v", body)
		}
		if _, exists := body["receivedChunks"]; exists {
			t.Fatal("summary must not look like a full index list")
		}
		want := float64(1)
		if index == 0 {
			want = 2
		}
		if body["receivedCount"] != want || body["complete"] != (want == 2) {
			t.Fatalf("summary progress: %v", body)
		}
	}
	full := putChunk(t, app, id, 0, make([]byte, 64<<10))
	requireStatus(t, full, http.StatusOK)
	if len(decode(t, full)["receivedChunks"].([]interface{})) != 2 {
		t.Fatal("default response lost full progress")
	}
	if len(decode(t, getUpload(t, app, id))["receivedChunks"].([]interface{})) != 2 {
		t.Fatal("GET lost resume indices")
	}
	if err := os.Remove(sessionPath(t, app, id)); err != nil {
		t.Fatal(err)
	}
	rebuilt := awaitUploadResponse(t, serveChunkBody(app, id, 1, io.NopCloser(bytes.NewReader(make([]byte, 64<<10))), 64<<10, "?progress=summary"))
	requireStatus(t, rebuilt, http.StatusOK)
	if decode(t, rebuilt)["receivedCount"] != float64(1) {
		t.Fatal("rebuilt file retained old progress")
	}
}

func TestCleanupRechecksBothOwnersIncludingLegacyNames(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	id := initUpload(t, app, "owned.bin", 512, "application/octet-stream", "owner-env")["uploadId"].(string)
	path := sessionPath(t, app, id)
	// A stale purge candidate is never sufficient permission to delete.
	app.deleteUploadVictimFiles([]repository.UploadPurgeVictim{{UploadID: id, StagedPath: path}})
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stale candidate removed live upload: %v", err)
	}
	legacy := filepath.Join(storage.LegacyUploadRoot(app.Settings.FileStorageDir), "old", "kept.part.123")
	if err := os.MkdirAll(filepath.Dir(legacy), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	clip, err := app.Repo.CreateClip(repository.CreateClipParams{ClipType: models.ClipTypeFile, ExpiresAtMs: futureTimestamp(2), EnvironmentID: "owner-env", StoredFile: &models.StoredFile{Name: "kept", Size: 4, Mime: "text/plain", Path: legacy}})
	if err != nil {
		t.Fatal(err)
	}
	app.sweepOrphanUploadFiles()
	if got, err := os.ReadFile(legacy); err != nil || string(got) != "kept" {
		t.Fatalf("legacy owner removed: %q %v", got, err)
	}
	if _, err := app.Repo.DeleteClip(clip.ID, "owner-env"); err != nil {
		t.Fatal(err)
	}
}

func TestInitializerPublicationBlocksReplayAndSweep(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	created, resume := make(chan struct{}), make(chan struct{})
	var resumeOnce sync.Once
	release := func() {
		resumeOnce.Do(func() {
			close(resume)
		})
	}
	defer release()
	app.preallocateUploadFn = func(path string, size int64) error {
		if err := storage.CreateUploadFile(path, size); err != nil {
			return err
		}
		close(created)
		<-resume
		return nil
	}
	initDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		initDone <- initRaw(t, app, "publishing.bin", 512, "publishing-env", "publishing-key")
	}()
	awaitUploadSignal(t, created)
	session, err := app.Repo.GetUploadSessionByRequestID("publishing-env", "publishing-key")
	if err != nil || session == nil {
		t.Fatalf("initializer row: %+v %v", session, err)
	}
	swept := make(chan struct{})
	go func() {
		app.sweepOrphanUploadFiles()
		close(swept)
	}()
	awaitUploadWriter(t, &app.uploadLocks, pathKey(session.StagedPath))
	replayDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		replayDone <- initRaw(t, app, "publishing.bin", 512, "publishing-env", "publishing-key")
	}()
	awaitUploadWriter(t, &app.uploadLocks, "init:publishing-env\x00publishing-key")
	select {

	case <-replayDone:
		t.Fatal("replay escaped an unfinished initializer")

	default:
	}
	release()
	requireStatus(t, awaitUploadResponse(t, initDone), http.StatusCreated)
	replay := awaitUploadResponse(t, replayDone)
	requireStatus(t, replay, http.StatusOK)
	if decode(t, replay)["uploadId"] != session.ID {
		t.Fatal("replay changed identity")
	}
	awaitUploadSignal(t, swept)
	if _, err := os.Stat(session.StagedPath); err != nil {
		t.Fatalf("sweep removed newly published file: %v", err)
	}
}

func TestInterruptedOverwriteReopenNeverRestoresOldReceipt(t *testing.T) {
	for _, stage := range []string{"invalidated", "partially written", "synced before receipt"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			app, repo := newTestAppOnDir(t, dir, nil)
			before, after := bytes.Repeat([]byte{1}, 4096), bytes.Repeat([]byte{2}, 4096)
			id := initUpload(t, app, "interrupted.bin", 4096, "application/octet-stream", "interrupted-env")["uploadId"].(string)
			requireStatus(t, putChunk(t, app, id, 0, before), http.StatusOK)
			if err := repo.PrepareChunkWrite(id, 0, 4096); err != nil {
				t.Fatal(err)
			}
			path := sessionPath(t, app, id)
			switch stage {
			case "partially written":
				f, err := os.OpenFile(path, os.O_WRONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				_, writeErr := f.WriteAt(after[:1024], 0)
				closeErr := f.Close()
				if writeErr != nil || closeErr != nil {
					t.Fatalf("fixture write: %v %v", writeErr, closeErr)
				}
			case "synced before receipt":
				if _, err := storage.WriteChunkRange(path, 0, 4096, bytes.NewReader(after)); err != nil {
					t.Fatal(err)
				}
			}
			// Reopen a deliberately interrupted state. This is a process-state
			// recovery fixture, not a simulated hardware power loss.
			if err := repo.Close(); err != nil {
				t.Fatal(err)
			}
			fresh, freshRepo := newTestAppOnDir(t, dir, nil)
			defer freshRepo.Close()
			if err := fresh.ReconcileUploadsOnStartup(); err != nil {
				t.Fatal(err)
			}
			if count, _ := freshRepo.CountReceivedChunks(id); count != 0 {
				t.Fatal("reopen resurrected old receipt")
			}
			requireStatus(t, completeUpload(t, fresh, id, nil), http.StatusBadRequest)
			requireStatus(t, putChunk(t, fresh, id, 0, after), http.StatusOK)
			requireStatus(t, completeUpload(t, fresh, id, nil), http.StatusCreated)
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, after) {
				t.Fatalf("resumed bytes: %v", err)
			}
		})
	}
}

func TestHistoricalClipReferenceSurvivesAbortWithoutClipID(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	data := deterministicBytes(512)
	id := initUpload(t, app, "historical.bin", 512, "application/octet-stream", "historical-env")["uploadId"].(string)
	requireStatus(t, putChunk(t, app, id, 0, data), http.StatusOK)
	s, err := app.Repo.GetUploadSession(id)
	if err != nil {
		t.Fatal(err)
	}
	clip, err := app.Repo.CreateClip(repository.CreateClipParams{ClipType: models.ClipTypeFile, ExpiresAtMs: s.ClipExpiresAt,
		EnvironmentID: s.EnvironmentID, StoredFile: &models.StoredFile{Name: s.Filename, Path: s.StagedPath, Size: s.FileSize, Mime: s.MimeType}})
	if err != nil {
		t.Fatal(err)
	}
	// This is the old split-commit window: an active row has no clip_id but
	// its path is already delivered by a clip. Cancel must preserve that owner.
	requireStatus(t, do(t, app, http.MethodDelete, "/api/uploads/"+id, nil), http.StatusOK)
	file := do(t, app, http.MethodGet, "/api/clips/"+clip.ID+"/file?environmentId=historical-env", nil)
	requireStatus(t, file, http.StatusOK)
	if !bytes.Equal(file.Body.Bytes(), data) {
		t.Fatal("abort removed historical delivery")
	}
	if reserved, _ := app.Repo.UploadQuotaValue(); reserved != 0 {
		t.Fatalf("abort reservation = %d", reserved)
	}
}

func TestSweepRetainsFilesWhenOwnershipQueryFails(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	path := filepath.Join(app.Settings.FileStorageDir, "unknown-owner.part.1")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("keep on uncertainty"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.Repo.Close(); err != nil {
		t.Fatal(err)
	}
	app.sweepOrphanUploadFiles()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("failed query authorized deletion: %v", err)
	}
}
