package manager

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/puzpuzpuz/xsync/v4"
	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/arr"
	debrid "github.com/sirrobot01/decypharr/pkg/debrid/common"
	"github.com/sirrobot01/decypharr/pkg/debrid/types"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

type manualDownloadProvider struct {
	debrid.Client
}

func (manualDownloadProvider) Config() config.Debrid {
	return config.Debrid{Name: "test-provider", Provider: "torbox"}
}

func (manualDownloadProvider) Logger() zerolog.Logger {
	return zerolog.Nop()
}

func (manualDownloadProvider) SubmitMagnet(torrent *types.Torrent) (*types.Torrent, error) {
	torrent.Id = "provider-id"
	torrent.Debrid = "test-provider"
	torrent.Status = types.TorrentStatusDownloaded
	return torrent, nil
}

func (manualDownloadProvider) CheckStatus(torrent *types.Torrent) (*types.Torrent, error) {
	return torrent, nil
}

func TestAddNewTorrentAllowsManualDownloadWithoutArr(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(config.Reset)

	store, err := storage.NewStorage(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	clients := xsync.NewMap[string, debrid.Client]()
	clients.Store("test-provider", manualDownloadProvider{})
	jobs := make(chan *Job, 1)
	jobQueue := NewJobQueue(context.Background(), 1, func(_ context.Context, job *Job) {
		jobs <- job
	})
	t.Cleanup(jobQueue.Close)

	const infoHash = "0123456789012345678901234567890123456789"
	m := &Manager{
		storage:            store,
		clients:            clients,
		logger:             zerolog.Nop(),
		queue:              newQueue(store, ""),
		jobQueue:           jobQueue,
		torrentSubmissions: newTorrentSubmissionGate(time.Minute),
	}
	request := NewTorrentRequest(
		"test-provider", "/downloads", &utils.Magnet{InfoHash: infoHash, Name: "manual.torrent"},
		arr.Arr{}, config.DownloadActionDownload, nil, "", ImportTypeAPI, false,
	)

	if err := m.AddNewTorrent(t.Context(), request); err != nil {
		t.Fatalf("manual download without Arr failed: %v", err)
	}

	entry, err := m.queue.GetTorrent(infoHash)
	if err != nil {
		t.Fatal(err)
	}
	if entry.Category != "" || entry.SavePath != "/downloads" {
		t.Fatalf("manual download entry has category=%q savePath=%q", entry.Category, entry.SavePath)
	}

	select {
	case job := <-jobs:
		if job.Request.Arr.Name != "" {
			t.Fatalf("queued request Arr = %q, want empty", job.Request.Arr.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("manual download was not queued")
	}
}
