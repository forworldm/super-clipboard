package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestConcurrentDownloadClaimsAcrossEndpoints(t *testing.T) {
	for _, mode := range []string{"text raw", "text html", "file owner", "file raw"} {
		t.Run(mode, func(t *testing.T) {
			app := newTestApp(t, smallChunkSettings())
			const env = "one-claim"
			code := "12345"
			var created *httptest.ResponseRecorder
			var expected []byte
			if mode == "text raw" || mode == "text html" {
				created = do(t, app, http.MethodPost, "/api/clips", textClipBody(env, &code, 1))
			} else {
				expected = deterministicBytes(4096)
				init := initClipUpload(t, app, "once.bin", int64(len(expected)), "application/octet-stream", env, map[string]interface{}{"accessCode": code, "maxDownloads": 1})
				id := init["uploadId"].(string)
				requireStatus(t, putChunk(t, app, id, 0, expected), http.StatusOK)
				created = completeUpload(t, app, id, nil)
			}
			requireStatus(t, created, http.StatusCreated)
			clipID := decode(t, created)["id"].(string)
			url := "/" + code + "/raw"
			if mode == "text html" {
				url = "/" + code
			}
			if mode == "file owner" {
				url = "/api/clips/" + clipID + "/file?environmentId=" + env
			}
			const requests = 16
			start := make(chan struct{})
			responses := make(chan *httptest.ResponseRecorder, requests)
			var wg sync.WaitGroup
			for i := 0; i < requests; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					responses <- do(t, app, http.MethodGet, url, nil)
				}()
			}
			close(start)
			wg.Wait()
			close(responses)
			accepted := 0
			for response := range responses {
				switch response.Code {
				case http.StatusOK:
					accepted++
					if expected != nil && !bytes.Equal(expected, response.Body.Bytes()) {
						t.Fatal("last allowed file response lost its bytes")
					}
				case http.StatusNotFound, http.StatusGone:
				default:
					t.Fatalf("unexpected status: %d %s", response.Code, response.Body.String())
				}
			}
			if accepted != 1 {
				t.Fatalf("successful responses = %d", accepted)
			}
			waitFor(t, func() bool {
				clip, _ := app.Repo.GetClip(clipID)
				return clip == nil
			})
			if stored, err := app.Repo.ClipQuotaValue(); err != nil || stored != 0 {
				t.Fatalf("stored charge not returned: %d %v", stored, err)
			}
		})
	}
}
