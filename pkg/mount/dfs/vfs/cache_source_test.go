package vfs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	appconfig "github.com/sirrobot01/decypharr/internal/config"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/mount/dfs/vfs/ranges"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// openPersistedItem seeds a fully cached file whose metadata records
// cachedSource, then opens it for an entry whose TorBox file id is fileID.
func openPersistedItem(t *testing.T, cachedSource, fileID string) (*CacheItem, string) {
	t.Helper()
	const (
		entryName = "Movie"
		filename  = "movie.mkv"
		fileSize  = int64(64 << 10)
	)
	cacheDir := t.TempDir()
	entryDir := filepath.Join(cacheDir, entryName)
	if err := os.MkdirAll(entryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataPath := filepath.Join(entryDir, filename)
	if err := os.WriteFile(dataPath, make([]byte, fileSize), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	meta, err := json.Marshal(ItemInfo{Size: fileSize, Rs: ranges.Ranges{{Pos: 0, Size: fileSize}}, ModTime: now, ATime: now, Source: cachedSource})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataPath+".json", meta, 0o644); err != nil {
		t.Fatal(err)
	}
	entry := &storage.Entry{
		Name: entryName, InfoHash: "h", Protocol: appconfig.ProtocolTorrent, ActiveProvider: "torbox",
		Files: map[string]*storage.File{filename: {Name: filename, Size: fileSize}},
		Providers: map[string]*storage.ProviderEntry{"torbox": {Provider: "torbox", ID: "7",
			Files: map[string]*storage.ProviderFile{filename: {Id: fileID, Link: "torbox://7/" + fileID}}}},
	}
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = cacheDir
	cfg.CacheCleanupInterval = time.Hour
	cache, err := NewCache(context.Background(), &persistedNZBBackend{entry: entry}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cache.logger = zerolog.Nop()
	t.Cleanup(func() { _ = cache.Close() })
	item, err := cache.GetItem(entryName, filename, fileSize)
	if err != nil {
		t.Fatal(err)
	}
	return item, dataPath
}

func cachedSource(item *CacheItem) string {
	item.metaMu.RLock()
	defer item.metaMu.RUnlock()
	return item.info.Source
}

func cachedBytes(item *CacheItem) int64 {
	item.metaMu.RLock()
	defer item.metaMu.RUnlock()
	return item.info.Rs.Size()
}

func TestCacheDropsBytesFromARenumberedFile(t *testing.T) {
	item, _ := openPersistedItem(t, "torbox:7/0", "1")
	if got := cachedBytes(item); got != 0 {
		t.Fatalf("kept %d bytes cached from the old file id", got)
	}
	if got := item.cache.pool.Stats().DiskInUse; got != 0 {
		t.Fatalf("dropped bytes still charged to the disk pool: %d", got)
	}
	if got := cachedSource(item); got != "torbox:7/1" {
		t.Fatalf("source=%q", got)
	}
}

func TestCacheKeepsBytesFromTheSameFile(t *testing.T) {
	item, _ := openPersistedItem(t, "torbox:7/1", "1")
	if cachedBytes(item) == 0 {
		t.Fatal("dropped cache for an unchanged file")
	}
	if got := item.cache.pool.Stats().DiskInUse; got != 64<<10 {
		t.Fatalf("disk pool=%d, want the kept 64 KiB", got)
	}
}

func TestCacheKeepsAndTagsLegacyMetadata(t *testing.T) {
	item, _ := openPersistedItem(t, "", "1")
	if cachedBytes(item) == 0 {
		t.Fatal("dropped legacy cache without a recorded source")
	}
	if got := cachedSource(item); got != "torbox:7/1" {
		t.Fatalf("legacy metadata not tagged: %q", got)
	}
}
