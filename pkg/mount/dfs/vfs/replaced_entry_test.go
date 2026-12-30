package vfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/appendstore"
	appconfig "github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/pkg/manager"
	dfsconfig "github.com/sirrobot01/decypharr/pkg/mount/dfs/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

const (
	replacedFolder = "Some.Show.S03"
	replacedFile   = "Some.Show.S03E11.mkv"
	replacedSize   = int64(256 << 10)
)

// replaceableBackend resolves a name to whichever entry holds it now. Only
// entries listed in data can be streamed; the others fail for good, like a
// torrent whose file the debrid no longer has.
type replaceableBackend struct {
	mu      sync.Mutex
	current *storage.Entry
	data    map[string][]byte
	opened  []string
	tracked []string
}

func (b *replaceableBackend) set(entry *storage.Entry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.current = entry
}

func (b *replaceableBackend) openedHashes() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.opened...)
}

func (b *replaceableBackend) GetEntryByName(string, string) (*storage.Entry, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current == nil {
		return nil, appendstore.ErrKeyNotFound
	}
	return b.current, nil
}

func (b *replaceableBackend) TrackStream(entry *storage.Entry, _, _ string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tracked = append(b.tracked, entry.InfoHash)
	return entry.InfoHash
}

func (b *replaceableBackend) UntrackStream(string) {}

func (b *replaceableBackend) OpenStreamUntrackedForCache(_ context.Context, entry *storage.Entry, _ string, offset int64) (manager.StreamReader, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.opened = append(b.opened, entry.InfoHash)
	data, ok := b.data[entry.InfoHash]
	if !ok {
		return nil, customerror.NewPermanentError(errors.New("file is gone"))
	}
	r := bytes.NewReader(data)
	if _, err := r.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	return &memoryStream{r}, nil
}

type memoryStream struct{ *bytes.Reader }

func (s *memoryStream) Close() error { return nil }
func (s *memoryStream) Prime() error { return nil }

func replacedEntry(infohash string, size int64) *storage.Entry {
	return &storage.Entry{
		Name:     replacedFolder,
		InfoHash: infohash,
		Protocol: appconfig.ProtocolTorrent,
		Files: map[string]*storage.File{
			replacedFile: {Name: replacedFile, Size: size, InfoHash: infohash},
		},
	}
}

func replacedData(seed byte, size int64) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*13) + seed
	}
	return data
}

func openReplaced(t *testing.T, cache *Cache, size int64) *StreamingFile {
	t.Helper()
	item, err := cache.GetItem(replacedFolder, replacedFile, size)
	if err != nil {
		t.Fatal(err)
	}
	file := NewStreamingFile(item)
	if file == nil {
		t.Fatal("NewStreamingFile returned nil")
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func newReplacedCache(t *testing.T, backend Backend) *Cache {
	t.Helper()
	cfg := dfsconfig.DefaultFuseConfig()
	cfg.CacheDir = t.TempDir()
	cfg.CacheCleanupInterval = time.Hour
	cache, err := NewCache(context.Background(), backend, cfg)
	if err != nil {
		t.Fatal(err)
	}
	cache.logger = zerolog.Nop()
	t.Cleanup(func() { _ = cache.Close() })
	return cache
}

func readReplaced(file *StreamingFile, off int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := make([]byte, 16<<10)
	n, err := file.ReadAtContext(ctx, got, off)
	return got[:n], err
}

// A dead torrent is deleted and another release with the same folder and file
// names is added, while a client still has the file open. The open handle
// keeps the cache item alive, so reads must follow the name to the new entry.
func TestReplacedEntryIsReadWhileFileStaysOpen(t *testing.T) {
	want := replacedData(1, replacedSize)
	backend := &replaceableBackend{
		current: replacedEntry("old", replacedSize),
		data:    map[string][]byte{"new": want},
	}
	cache := newReplacedCache(t, backend)

	held := openReplaced(t, cache, replacedSize)
	if _, err := readReplaced(held, 0); err == nil {
		t.Fatal("read of the dead entry succeeded")
	}

	backend.set(replacedEntry("new", replacedSize))
	// Skip the breaker's cooldown rather than wait two minutes.
	held.item.downloaders.Load().expireCircuitForTest()

	for name, file := range map[string]*StreamingFile{
		"new handle":  openReplaced(t, cache, replacedSize),
		"held handle": held,
	} {
		got, err := readReplaced(file, 0)
		if err != nil {
			t.Fatalf("%s: %v (streams opened from %q)", name, err, backend.openedHashes())
		}
		if !bytes.Equal(got, want[:len(got)]) {
			t.Fatalf("%s returned the wrong bytes", name)
		}
	}
	if hashes := backend.openedHashes(); hashes[len(hashes)-1] != "new" {
		t.Fatalf("streams opened from %q, want the last from the new entry", hashes)
	}
}

// Deleting an entry must not cut off a client that is still reading it.
func TestDeletedEntryKeepsStreamingToOpenHandle(t *testing.T) {
	want := replacedData(1, replacedSize)
	backend := &replaceableBackend{
		current: replacedEntry("old", replacedSize),
		data:    map[string][]byte{"old": want},
	}
	cache := newReplacedCache(t, backend)
	file := openReplaced(t, cache, replacedSize)

	backend.set(nil)
	got, err := readReplaced(file, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want[:len(got)]) {
		t.Fatal("wrong bytes")
	}
}

// A handle opened on one size must never be fed another file's bytes.
func TestReplacementOfAnotherSizeIsNotMixedIntoOpenHandle(t *testing.T) {
	want := replacedData(1, replacedSize)
	backend := &replaceableBackend{
		current: replacedEntry("old", replacedSize),
		data: map[string][]byte{
			"old": want,
			"new": replacedData(99, replacedSize*2),
		},
	}
	cache := newReplacedCache(t, backend)
	file := openReplaced(t, cache, replacedSize)

	backend.set(replacedEntry("new", replacedSize*2))
	got, err := readReplaced(file, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want[:len(got)]) {
		t.Fatal("the open handle was served the other file's bytes")
	}
}

func (dls *Downloaders) expireCircuitForTest() {
	dls.mu.Lock()
	defer dls.mu.Unlock()
	dls.resetCircuitLocked()
	dls.errorCount = 0
	dls.lastErr = nil
}
