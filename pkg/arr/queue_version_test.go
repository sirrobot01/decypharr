package arr

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// FuzzCleanupQueueServesAPIVersion states the cleanup routing invariant: for
// every arr type and any queue item status/message, every request CleanupQueue
// issues (queue, queue/bulk, manualimport, command) targets the API version the
// instance serves. The fake arr answers only that version and 404s everything
// else — exactly how Lidarr and Readarr behave against v3 — so a hardcoded
// version fails the invariant for the v1-only types.
func FuzzCleanupQueueServesAPIVersion(f *testing.F) {
	types := []Type{Sonarr, Radarr, Lidarr, Readarr}
	for i := range types {
		f.Add(uint8(i), "warning", "release was matched to series by ID")
		f.Add(uint8(i), "failed", "Failed download")
	}
	f.Fuzz(func(t *testing.T, kind uint8, status, message string) {
		typ := types[kind%uint8(len(types))]
		version := typ.APIVersion()

		var mu sync.Mutex
		var paths []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			if !strings.HasPrefix(r.URL.Path, "/api/"+version+"/") {
				http.NotFound(w, r)
				return
			}
			switch {
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/queue"):
				var record QueueSchema
				record.Id = 1
				record.Status = "failed"
				record.TrackedDownloadStatus = status
				record.DownloadId = "d-1"
				record.StatusMessages = append(record.StatusMessages, struct {
					Title    string   `json:"title"`
					Messages []string `json:"messages"`
				}{Title: "Release", Messages: []string{message}})
				_ = json.NewEncoder(w).Encode(QueueResponseScheme{TotalRecords: 1, Records: []QueueSchema{record}})
			case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/manualimport"):
				_, _ = w.Write([]byte(`[]`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		}))
		t.Cleanup(server.Close)

		s := testService(Arr{Host: server.URL, Token: "secret", Type: typ})
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatalf("CleanupQueue against %s (serves %s): %v", typ, version, err)
		}

		mu.Lock()
		defer mu.Unlock()
		if len(paths) == 0 {
			t.Fatal("cleanup issued no requests")
		}
		for _, p := range paths {
			if !strings.HasPrefix(p, "/api/"+version+"/") {
				t.Fatalf("type %s serves %s but cleanup requested %s", typ, version, p)
			}
		}
	})
}
