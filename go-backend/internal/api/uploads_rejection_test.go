package api

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"
	"time"

	"github.com/pixia1234/super-clipboard/backend/internal/config"
)

func TestRejectedChunkDoesNotDrainSlowHTTPBody(t *testing.T) {
	for _, reason := range []string{"global cap", "session cap", "invalid index", "invalid progress"} {
		t.Run(reason, func(t *testing.T) {
			app := newTestApp(t, func(s *config.Settings) {
				smallChunkSettings()(s)
				s.MaxInflightChunks = 1
				s.MaxInflightChunksPerUpload = 1
				if reason == "session cap" {
					s.MaxInflightChunks = 2
				}
			})
			id := initUpload(t, app, "reject.bin", 512, "application/octet-stream", "reject-owner")["uploadId"].(string)
			wantStatus := http.StatusBadRequest
			path := "/api/uploads/" + id + "/chunks/0"
			if reason == "global cap" || reason == "session cap" {
				heldID := id
				if reason == "global cap" {
					heldID = "another-upload"
				}
				_, _, global, perUpload := app.Settings.EffectiveUploadLimits()
				leave, ok := app.chunkAdmission.enter(heldID, global, perUpload)
				if !ok {
					t.Fatal("unable to occupy admission slot")
				}
				defer leave()
				wantStatus = http.StatusTooManyRequests
			} else if reason == "invalid index" {
				path = "/api/uploads/" + id + "/chunks/-1"
			} else {
				path += "?progress=invalid"
			}
			returned, closed := make(chan struct{}), make(chan struct{})
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(returned)
				app.ServeHTTP(w, r)
			}))
			server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateClosed {
					close(closed)
				}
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
			// A small unread body triggers net/http's normal automatic drain.
			// Deliberately send no payload and keep the connection open.
			if _, err := fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: %s\r\nContent-Length: 512\r\n\r\n", path, address); err != nil {
				t.Fatal(err)
			}
			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("rejection waited for body bytes: %v", err)
			}
			defer response.Body.Close()
			if response.StatusCode != wantStatus || !response.Close {
				t.Fatalf("rejection status=%d close=%v", response.StatusCode, response.Close)
			}
			if wantStatus == http.StatusTooManyRequests && response.Header.Get("Retry-After") != "1" {
				t.Fatal("admission rejection lost Retry-After")
			}
			if _, err := io.ReadAll(response.Body); err != nil {
				t.Fatalf("rejection body: %v", err)
			}
			awaitUploadSignal(t, returned)
			awaitUploadSignal(t, closed)
			if count, err := app.Repo.CountReceivedChunks(id); err != nil || count != 0 {
				t.Fatalf("rejected body changed receipts: %d %v", count, err)
			}
		})
	}
}

func TestRejectedHTTP2ChunkKeepsConnectionUsable(t *testing.T) {
	app := newTestApp(t, func(s *config.Settings) {
		smallChunkSettings()(s)
		s.MaxInflightChunks = 1
	})
	id := initUpload(t, app, "reject-h2.bin", 512, "application/octet-stream", "reject-h2-owner")["uploadId"].(string)
	leave, ok := app.chunkAdmission.enter("busy-upload", 1, 1)
	if !ok {
		t.Fatal("unable to occupy admission slot")
	}
	defer leave()
	server := httptest.NewUnstartedServer(app)
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	client := server.Client()
	ctx, cancel := context.WithTimeout(context.Background(), 5 * time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.URL+"/api/uploads/"+id+"/chunks/0", reader)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(req)
	if err != nil {
		t.Fatalf("HTTP/2 rejection waited for the body: %v", err)
	}
	defer response.Body.Close()
	if response.ProtoMajor != 2 || response.StatusCode != http.StatusTooManyRequests || response.Header.Get("Retry-After") != "1" {
		t.Fatalf("HTTP/2 rejection: %s %d", response.Proto, response.StatusCode)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatal(err)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	reused := make(chan bool, 1)
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		select {
		case reused <- info.Reused:
		default:
		}
	}}
	req, err = http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, server.URL+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	next, err := client.Do(req)
	if err != nil {
		t.Fatalf("connection unusable after rejected stream: %v", err)
	}
	defer next.Body.Close()
	if next.ProtoMajor != 2 || next.StatusCode != http.StatusOK {
		t.Fatalf("next request: %s %d", next.Proto, next.StatusCode)
	}
	select {
	case wasReused := <-reused:
		if !wasReused {
			t.Fatal("HTTP/2 rejection closed the connection")
		}
	default:
		t.Fatal("connection reuse was not observed")
	}
}
