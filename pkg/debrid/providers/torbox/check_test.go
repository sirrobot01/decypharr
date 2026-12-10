package torbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/request"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
)

func TestCheckFileHonorsCancellation(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)
	for _, cancelBefore := range []bool{true, false} {
		name := "during request"
		if cancelBefore {
			name = "before request"
		}
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				close(started)
				<-r.Context().Done()
			}))
			defer server.Close()
			provider := &Torbox{Host: server.URL, client: request.New(request.WithMaxRetries(0))}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if cancelBefore {
				provider.downloadPresentAt = time.Now()
				cancel()
			}
			done := make(chan error, 1)
			go func() { done <- provider.CheckFile(ctx, "hash", "torbox://17/1") }()
			if !cancelBefore {
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("request did not start")
				}
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("CheckFile = %v, want context.Canceled", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("check did not stop after cancellation")
			}
		})
	}
}

// TorBox can flag a torrent finished before it attaches the file list; an
// instant-cached torrent was observed serving download_finished=true with an
// empty files array, the files themselves appearing seconds later.
func TestCheckStatusRepollsWhenFilesArriveLate(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		files := ""
		if hits.Add(1) > 1 {
			files = `,"files":[{"id":1,"name":"Show/episode.mkv","size":1024,"absolute_path":"Show/episode.mkv"},{"id":2,"name":"Show/episode.mp4","size":2048,"absolute_path":"Show/episode.mp4"}]`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"success":true,"data":{"id":17,"hash":"692e27141fcd03172b8e12f02cc58887e86af1a8","name":"Show","size":3072,"download_state":"completed","download_finished":true,"progress":1%s}}`, files)
	}))
	defer server.Close()

	emptyFilesRepollDelay = 10 * time.Millisecond
	t.Cleanup(func() { emptyFilesRepollDelay = 5 * time.Second })

	provider := &Torbox{Host: server.URL, client: request.New(request.WithMaxRetries(0))}
	torrent := &types.Torrent{Id: "17", InfoHash: "692e27141fcd03172b8e12f02cc58887e86af1a8"}

	got, err := provider.CheckStatus(torrent)
	if err != nil {
		t.Fatalf("CheckStatus = %v, want nil", err)
	}
	if got.Status != types.TorrentStatusDownloaded {
		t.Fatalf("status = %q, want %q", got.Status, types.TorrentStatusDownloaded)
	}
	if len(got.Files) != 2 {
		t.Fatalf("files = %d, want 2 (late-arriving file list should be picked up)", len(got.Files))
	}
	if n := hits.Load(); n != 2 {
		t.Fatalf("api hits = %d, want 2", n)
	}
}

// When the file list never arrives, CheckStatus must still return the
// Downloaded status rather than erroring: callers act on the error by
// deleting the torrent from the debrid service, which would throw away a
// finished download over a cosmetic gap.
func TestCheckStatusReturnsDownloadedWhenFilesStayEmpty(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"success":true,"data":{"id":17,"hash":"692e27141fcd03172b8e12f02cc58887e86af1a8","name":"Show","size":0,"download_state":"completed","download_finished":true,"progress":1}}`)
	}))
	defer server.Close()

	emptyFilesRepollAttempts = 2
	emptyFilesRepollDelay = 10 * time.Millisecond
	t.Cleanup(func() {
		emptyFilesRepollAttempts = 3
		emptyFilesRepollDelay = 5 * time.Second
	})

	provider := &Torbox{Host: server.URL, client: request.New(request.WithMaxRetries(0))}

	got, err := provider.CheckStatus(&types.Torrent{Id: "17"})
	if err != nil {
		t.Fatalf("CheckStatus = %v, want nil", err)
	}
	if got.Status != types.TorrentStatusDownloaded {
		t.Fatalf("status = %q, want %q", got.Status, types.TorrentStatusDownloaded)
	}
	if len(got.Files) != 0 {
		t.Fatalf("files = %d, want 0", len(got.Files))
	}
	if n := hits.Load(); n != 3 {
		t.Fatalf("api hits = %d, want 3 (initial check + 2 repolls)", n)
	}
}
