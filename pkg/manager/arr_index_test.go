package manager

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/arr"
	"github.com/sirrobot01/decypharr/pkg/arr/reacquire"
)

func TestArrIndexOptOutKeepsStoredBindings(t *testing.T) {
	previousPath := config.GetMainPath()
	config.SetConfigPath(t.TempDir())
	t.Cleanup(func() { config.SetConfigPath(previousPath) })

	m := &Manager{config: &config.Config{}, arr: arr.New(), logger: zerolog.Nop()}
	m.initArrServices()
	if m.arrIndexer == nil || m.arrService == nil {
		t.Fatal("expected indexing and reacquisition services by default")
	}
	t.Cleanup(func() { _ = m.arrService.Close() })
	if err := m.arrService.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	binding := reacquire.Binding{
		ArrName: "radarr", ArrType: arr.Radarr, ArrInstanceFingerprint: "test-instance",
		EntryID: "entry", EntryFileID: "file", DownloadID: "download",
		ArrFileID: 2, MovieID: 1, LibraryPath: "/library/movie.mkv", Confidence: reacquire.ConfidenceExactPath,
	}
	if err := m.arrService.UpsertBinding(binding); err != nil {
		t.Fatal(err)
	}
	if err := m.arrService.Close(); err != nil {
		t.Fatal(err)
	}

	disabled := &Manager{config: &config.Config{DisableArrIndexing: true}, arr: arr.New(), logger: zerolog.Nop()}
	disabled.initArrServices()
	if disabled.arrService == nil {
		t.Fatal("reacquisition service was disabled with the indexer")
	}
	t.Cleanup(func() { _ = disabled.arrService.Close() })
	if disabled.arrIndexer != nil || disabled.RefreshArrIndex() || disabled.ReindexArrEntry("radarr", "entry") {
		t.Fatal("indexing is still available after opting out")
	}
	if err := disabled.arrService.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := disabled.lookupArrBinding(binding.EntryID, binding.EntryFileID); !ok || got.MovieID != binding.MovieID {
		t.Fatalf("stored binding lookup = %+v, found = %t", got, ok)
	}
}
