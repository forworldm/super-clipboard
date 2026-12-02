package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/config"
)

type observedHTTPBody struct {
	io.ReadCloser
	once    sync.Once
	reading chan struct{}
}

func (b *observedHTTPBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.reading)
	})
	return b.ReadCloser.Read(p)
}

func TestServerContextCancelsBlockedSocketUpload(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	id := initUpload(t, app, "shutdown.bin", 512, "application/octet-stream", "shutdown-env")["uploadId"].(string)
	requireStatus(t, putChunk(t, app, id, 0, make([]byte, 512)), http.StatusOK)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reading, returned := make(chan struct{}), make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		r.Body = &observedHTTPBody{ReadCloser: r.Body, reading: reading}
		app.ServeHTTP(w, r)
	}))
	server.Config.BaseContext = func(net.Listener) context.Context {
		return ctx
	}
	server.Start()
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "PUT /api/uploads/%s/chunks/0 HTTP/1.1\r\nHost: %s\r\nContent-Length: 512\r\n\r\n", id, address); err != nil {
		t.Fatal(err)
	}
	awaitUploadSignal(t, reading)
	cancel()
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("shutdown cancellation: %d", response.StatusCode)
	}
	awaitUploadSignal(t, returned)
	if count, _ := app.Repo.CountReceivedChunks(id); count != 0 {
		t.Fatal("shutdown published receipt")
	}
}

// These are real socket tests. A context timeout around a blocked Reader alone
// would not make any of these requests finish.
func TestChunkHTTPReadIdleAndTotalDeadlines(t *testing.T) {
	for _, mode := range []string{"before first byte", "mid body", "drip feed"} {
		t.Run(mode, func(t *testing.T) {
			app := newTestApp(t, func(s *config.Settings) {
				smallChunkSettings()(s)
				s.UploadReadIdleSeconds = 1
				s.UploadReadTotalSeconds = 2
			})
			id := initUpload(t, app, "timeout.bin", 4096, "application/octet-stream", "timeout-env")["uploadId"].(string)
			// A timeout during a retry must invalidate an already valid receipt.
			requireStatus(t, putChunk(t, app, id, 0, make([]byte, 4096)), http.StatusOK)
			server := httptest.NewServer(app)
			defer server.Close()
			address := strings.TrimPrefix(server.URL, "http://")
			conn, err := net.DialTimeout("tcp", address, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(6 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprintf(conn, "PUT /api/uploads/%s/chunks/0 HTTP/1.1\r\nHost: %s\r\nContent-Length: 4096\r\n\r\n", id, address); err != nil {
				t.Fatal(err)
			}
			if mode == "mid body" {
				if _, err := conn.Write([]byte{1, 2, 3}); err != nil {
					t.Fatal(err)
				}
			}
			stop, writerDone := make(chan struct{}), make(chan struct{})
			if mode == "drip feed" {
				go func() {
					defer close(writerDone)
					ticker := time.NewTicker(100 * time.Millisecond)
					defer ticker.Stop()
					for {
						select {

						case <-stop:
							return

						case <-ticker.C:
							if _, err := conn.Write([]byte{1}); err != nil {
								return
							}
						}
					}
				}()
			} else {
				close(writerDone)
			}
			defer func() {
				close(stop)
				_ = conn.Close()
				awaitUploadSignal(t, writerDone)
			}()
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("timeout response: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status = %d", response.StatusCode)
			}
			// A subsequent normal request proves capacity and keep-alive state
			// are not permanently poisoned by the expired connection deadline.
			waitFor(t, func() bool {
				app.chunkAdmission.mu.Lock()
				defer app.chunkAdmission.mu.Unlock()
				return app.chunkAdmission.total == 0
			})
			if count, _ := app.Repo.CountReceivedChunks(id); count != 0 {
				t.Fatalf("timed-out overwrite kept receipt: %d", count)
			}
			requireStatus(t, putChunk(t, app, id, 0, make([]byte, 4096)), http.StatusOK)
		})
	}
}

func TestChunkDeadlineClearsForKeepAlive(t *testing.T) {
	app := newTestApp(t, smallChunkSettings())
	id := initUpload(t, app, "keepalive.bin", 512, "application/octet-stream", "keepalive-env")["uploadId"].(string)
	server := httptest.NewServer(app)
	defer server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	for i := 0; i < 2; i++ {
		if _, err := fmt.Fprintf(conn, "PUT /api/uploads/%s/chunks/0 HTTP/1.1\r\nHost: %s\r\nContent-Length: 512\r\n\r\n%s", id, address, strings.Repeat("a", 512)); err != nil {
			t.Fatal(err)
		}
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != http.StatusOK {
			t.Fatalf("keepalive request %d: %d", i, response.StatusCode)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
	}
}
