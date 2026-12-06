package fairplayrip

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

func TestStreamBodyResume(t *testing.T) {
	const interruptedAt = 117395
	const etag = "\"test-audio\""
	want := bytes.Repeat([]byte("abcdefghijklmnopq"), 12000)
	for _, scenario := range []string{"healthy", "HTTP2 reset", "changed ETag", "wrong Content-Range", "ignored Range", "retry limit"} {
		t.Run(scenario, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if r.ProtoMajor != 2 {
					t.Errorf("request used %s, want HTTP/2", r.Proto)
				}
				w.Header().Set("ETag", etag)
				if call == 1 {
					if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
						t.Error("initial GET should not request a range")
					}
					w.Header().Set("Content-Length", strconv.Itoa(len(want)))
					if scenario == "healthy" {
						w.Write(want)
						return
					}
					w.Write(want[:interruptedAt])
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler) // Emit an HTTP/2 INTERNAL_ERROR.
				}
				if r.Header.Get("Range") != fmt.Sprintf("bytes=%d-", interruptedAt) || r.Header.Get("If-Range") != etag {
					t.Errorf("unexpected resume headers: Range=%q If-Range=%q", r.Header.Get("Range"), r.Header.Get("If-Range"))
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if scenario == "ignored Range" {
					w.Write(want)
					return
				}
				start := interruptedAt
				if scenario == "wrong Content-Range" {
					start--
				}
				if scenario == "changed ETag" {
					w.Header().Set("ETag", "\"changed\"")
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(want)-1, len(want)))
				w.Header().Set("Content-Length", strconv.Itoa(len(want)-start))
				w.WriteHeader(http.StatusPartialContent)
				if scenario == "retry limit" {
					w.(http.Flusher).Flush()
					panic(http.ErrAbortHandler)
				}
				w.Write(want[start:])
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()

			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body := newStreamBody(server.Client(), req, res, cancel)
			defer body.close()
			got, err := io.ReadAll(body)

			wantCalls := int32(2)
			switch scenario {
			case "healthy":
				wantCalls = 1
				fallthrough
			case "HTTP2 reset":
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("read %d of %d bytes: %v", len(got), len(want), err)
				}
			default:
				if scenario == "retry limit" {
					wantCalls = 1 + maxResumeAttempts
				}
				if err == nil || !bytes.Equal(got, want[:interruptedAt]) {
					t.Fatalf("want original %d-byte prefix and an error, got %d bytes, %v", interruptedAt, len(got), err)
				}
			}
			if calls.Load() != wantCalls {
				t.Fatalf("%d requests, want %d", calls.Load(), wantCalls)
			}
		})
	}
}
