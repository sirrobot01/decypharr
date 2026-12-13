package arr

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/request"
)

const testQuality = `{"quality":{"id":3,"name":"WEBDL-1080p"},"revision":{"version":1,"real":0,"isRepack":false}}`

// sonarrCandidate is one entry of Sonarr's manualimport response. An empty
// episodes list is how Sonarr reports a file it could not match, such as an
// episode the series does not list.
func sonarrCandidate(path string, episodeIDs ...int) string {
	if len(episodeIDs) == 0 {
		return fmt.Sprintf(`{"path":%q,"folderName":"Show.S01","series":{"id":7},"seasonNumber":null,"episodes":[],"quality":%s,"rejections":[{"reason":"Invalid season or episode","type":"permanent"}]}`, path, testQuality)
	}
	episodes := make([]string, len(episodeIDs))
	for i, id := range episodeIDs {
		episodes[i] = fmt.Sprintf(`{"id":%d}`, id)
	}
	return fmt.Sprintf(`{"path":%q,"folderName":"Show.S01","series":{"id":7},"seasonNumber":1,"episodes":[%s],"quality":%s}`, path, strings.Join(episodes, ","), testQuality)
}

// fakeSonarr answers manualimport lookups with candidates and records each
// ManualImport command. Like Sonarr, it rejects a file with no episode IDs.
type fakeSonarr struct {
	candidates []string
	commands   atomic.Int64
	sent       [][]map[string]any
}

func (f *fakeSonarr) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v3/manualimport":
			_, _ = fmt.Fprintf(w, "[%s]", strings.Join(f.candidates, ","))
		case "POST /api/v3/command":
			f.commands.Add(1)
			var command struct {
				Files []map[string]any `json:"files"`
			}
			if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
				t.Error(err)
			}
			f.sent = append(f.sent, command.Files)
			for _, file := range command.Files {
				if ids, _ := file["episodeIds"].([]any); len(ids) == 0 {
					// Sonarr's ManualImportService throws ArgumentNullException here.
					t.Errorf("command sent a file with no episode IDs: %v", file["path"])
				}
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

func TestManualImportSkipsFilesSonarrCouldNotMatch(t *testing.T) {
	sonarr := &fakeSonarr{candidates: []string{
		sonarrCandidate("/downloads/Show.S01/Show.S01E01.mkv", 101),
		sonarrCandidate("/downloads/Show.S01/Show.S01E02.mkv", 102),
		// The release has an episode the series does not list.
		sonarrCandidate("/downloads/Show.S01/Show.S01E04.mkv"),
		sonarrCandidate("/downloads/Show.S01/Show.S01E03.mkv", 103),
	}}
	server := sonarr.serve(t)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	if err := s.ManualImport(t.Context(), "arr", "pack-1"); err != nil {
		t.Fatal(err)
	}
	if got := sonarr.commands.Load(); got != 1 {
		t.Fatalf("commands = %d, want 1", got)
	}
	var paths []string
	for _, file := range sonarr.sent[0] {
		paths = append(paths, file["path"].(string))
	}
	want := "/downloads/Show.S01/Show.S01E01.mkv,/downloads/Show.S01/Show.S01E02.mkv,/downloads/Show.S01/Show.S01E03.mkv"
	if got := strings.Join(paths, ","); got != want {
		t.Fatalf("imported %s, want %s", got, want)
	}
}

func TestManualImportSendsNothingWhenSonarrMatchedNoFile(t *testing.T) {
	sonarr := &fakeSonarr{candidates: []string{
		sonarrCandidate("/downloads/Show.S01/Show.S01E04.mkv"),
		`{"path":"/downloads/Show.S01/sample.mkv","series":null,"episodes":[],"quality":` + testQuality + `}`,
	}}
	server := sonarr.serve(t)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	err := s.ManualImport(t.Context(), "arr", "pack-1")
	if err == nil || !strings.Contains(err.Error(), "matched an episode") {
		t.Fatalf("ManualImport error = %v, want no matched episode", err)
	}
	if got := sonarr.commands.Load(); got != 0 {
		t.Fatalf("commands = %d, want 0", got)
	}
}

func TestManualImportWaitsForASlowLookup(t *testing.T) {
	// Sonarr inspects every file before it answers, which can take longer than
	// ordinary API calls are allowed to wait.
	sonarr := &fakeSonarr{candidates: []string{sonarrCandidate("/downloads/Show.S01/Show.S01E01.mkv", 101)}}
	var lookups atomic.Int64
	inner := sonarr.serve(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/manualimport" {
			lookups.Add(1)
			time.Sleep(400 * time.Millisecond)
		}
		proxy, err := http.NewRequestWithContext(r.Context(), r.Method, inner.URL+r.URL.RequestURI(), r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		proxy.Header = r.Header
		resp, err := http.DefaultClient.Do(proxy)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(server.Close)

	s := testService(Arr{Host: server.URL, Token: "secret", Type: Sonarr})
	// Ordinary reads give up long before the lookup answers.
	s.client = request.New(request.WithTimeout(0), request.WithMaxRetries(5), request.WithResponseHeaderTimeout(100*time.Millisecond))

	if err := s.ManualImport(t.Context(), "arr", "pack-1"); err != nil {
		t.Fatal(err)
	}
	if got := lookups.Load(); got != 1 {
		t.Fatalf("lookups = %d, want 1", got)
	}
	if got := sonarr.commands.Load(); got != 1 {
		t.Fatalf("commands = %d, want 1", got)
	}
}
