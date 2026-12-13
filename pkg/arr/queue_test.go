package arr

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestCleanupQueueImportsEachDownloadOnce(t *testing.T) {
	// A season pack appears once per episode, all with the same downloadId.
	record := `{"id":%d,"status":"completed","trackedDownloadStatus":"warning","downloadId":"pack-1","statusMessages":[{"title":"Release","messages":["Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible."]}]}`
	records := make([]string, 22)
	for i := range records {
		records[i] = fmt.Sprintf(record, i+1)
	}

	var lookups atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/queue":
			_, _ = fmt.Fprintf(w, `{"totalRecords":%d,"records":[%s]}`, len(records), strings.Join(records, ","))
		case "GET /api/v3/manualimport":
			lookups.Add(1)
			_, _ = fmt.Fprint(w, `[]`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("manual import lookups = %d, want 1", got)
	}
}

// stuckQueue serves a queue holding one season pack Sonarr refuses to import on
// its own, plus manualimport and command endpoints.
type stuckQueue struct {
	queued   atomic.Bool
	failNext atomic.Bool
	lookups  atomic.Int64
	commands atomic.Int64
}

func (q *stuckQueue) serve(t *testing.T) *httptest.Server {
	t.Helper()
	record := `{"id":%d,"status":"completed","trackedDownloadStatus":"warning","downloadId":"pack-1","statusMessages":[{"title":"Release","messages":["Found matching series via grab history, but release was matched to series by ID. Automatic import is not possible."]}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/queue":
			if !q.queued.Load() {
				_, _ = fmt.Fprint(w, `{"totalRecords":0,"records":[]}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"totalRecords":2,"records":[%s,%s]}`, fmt.Sprintf(record, 1), fmt.Sprintf(record, 2))
		case "GET /api/v3/manualimport":
			q.lookups.Add(1)
			_, _ = fmt.Fprint(w, `[{"path":"/downloads/Show.S01/Show.S01E01.mkv","series":{"id":7},"seasonNumber":1,"episodes":[{"id":101}],"quality":{"quality":{"id":3}}}]`)
		case "POST /api/v3/command":
			q.commands.Add(1)
			if q.failNext.CompareAndSwap(true, false) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{"id":1,"status":"queued"}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestCleanupQueueDoesNotImportTheSameDownloadTwice(t *testing.T) {
	q := &stuckQueue{}
	q.queued.Store(true)
	s := testService(Arr{Host: q.serve(t).URL, Token: "secret", Type: Sonarr})

	// The arr took the import but the download is still in its queue. Importing
	// it again would only replace the same files again.
	for range 3 {
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatal(err)
		}
	}
	if got := q.commands.Load(); got != 1 {
		t.Fatalf("manual import commands = %d, want 1", got)
	}
	if got := q.lookups.Load(); got != 1 {
		t.Fatalf("manual import lookups = %d, want 1", got)
	}

	// Once the download leaves the queue it is forgotten, so a download with
	// the same ID showing up later is imported again.
	q.queued.Store(false)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	q.queued.Store(true)
	if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
		t.Fatal(err)
	}
	if got := q.commands.Load(); got != 2 {
		t.Fatalf("manual import commands after the download came back = %d, want 2", got)
	}
}

func TestCleanupQueueRetriesAnImportTheArrRefused(t *testing.T) {
	q := &stuckQueue{}
	q.queued.Store(true)
	q.failNext.Store(true)
	s := testService(Arr{Host: q.serve(t).URL, Token: "secret", Type: Sonarr})

	for range 3 {
		if err := s.CleanupQueue(t.Context(), "arr"); err != nil {
			t.Fatal(err)
		}
	}
	// The first command failed, so the second cycle sends it again; the third
	// cycle sees it already went through.
	if got := q.commands.Load(); got != 2 {
		t.Fatalf("manual import commands = %d, want 2", got)
	}
}
