package repository

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMirrorHTTPRetrySmoke(t *testing.T) {
	for _, tc := range []struct {
		file         string
		status       int
		recover      bool
		wantRequests int32
	}{
		{"alertmanager-v0.26.0-linux-amd64.tar.gz", 503, true, 2},
		{"pd-v8.5.8-linux-amd64.tar.gz", 503, true, 2},
		{"tikv-v8.5.8-linux-amd64.tar.gz", 503, false, 5},
		{"tidb-v8.5.8-linux-amd64.tar.gz", 404, false, 1},
		{"tiflash-v8.5.8-linux-amd64.tar.gz", 504, true, 2},
	} {
		t.Run(tc.file, func(t *testing.T) {
			var requests int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := atomic.AddInt32(&requests, 1)
				if n == 1 || !tc.recover {
					w.WriteHeader(tc.status)
					return
				}
				_, _ = w.Write([]byte("complete response"))
			}))
			defer server.Close()
			mirror := NewMirror(server.URL, MirrorOptions{Progress: DisableProgress{}})
			if err := mirror.Open(); err != nil {
				t.Fatal(err)
			}
			defer mirror.Close()
			target := t.TempDir()
			err := mirror.Download(tc.file, target)
			data, readErr := os.ReadFile(filepath.Join(target, tc.file))
			if tc.recover {
				if err != nil || readErr != nil || string(data) != "complete response" {
					t.Fatalf("download = %v, read = %v, payload = %q", err, readErr, data)
				}
			} else if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(http.StatusText(tc.status))) || !os.IsNotExist(readErr) {
				t.Fatalf("download = %v, read = %v", err, readErr)
			}
			if got := atomic.LoadInt32(&requests); got != tc.wantRequests {
				t.Fatalf("requests = %d, want %d", got, tc.wantRequests)
			}
		})
	}
}
