package storage

import (
	"testing"

	debridTypes "github.com/sirrobot01/decypharr/pkg/debrid/types"
)

// remoteTorrent mirrors what TorBox's listing returns after it re-cached a
// torrent and renumbered its files: the movie moved from id 0 to id 1 and an
// .nfo took id 0.
func remoteTorrent(movieID string, links bool) *debridTypes.Torrent {
	link := func(id string) string {
		if !links {
			return ""
		}
		return "torbox://7/" + id
	}
	return &debridTypes.Torrent{
		Id: "7", Debrid: "torbox", Status: debridTypes.TorrentStatusDownloaded,
		Files: map[string]debridTypes.File{
			"movie.mkv": {Id: movieID, Name: "movie.mkv", Size: 100, Link: link(movieID)},
		},
	}
}

func storedPlacement() *ProviderEntry {
	return &ProviderEntry{
		Provider: "torbox", ID: "7", Status: debridTypes.TorrentStatusDownloaded,
		Files: map[string]*ProviderFile{"movie.mkv": {Id: "0", Link: "torbox://7/0", Path: "movie.mkv"}},
	}
}

func TestNeedsUpdateWhenProviderRenumbersFiles(t *testing.T) {
	if !storedPlacement().NeedsUpdate(remoteTorrent("1", true)) {
		t.Fatal("renumbered file id was not detected")
	}
}

func TestNeedsUpdateUnchangedFilesStayQuiet(t *testing.T) {
	if storedPlacement().NeedsUpdate(remoteTorrent("0", true)) {
		t.Fatal("unchanged placement reported as stale")
	}
}

func TestNeedsUpdateIgnoresRemoteFilesWithoutLinks(t *testing.T) {
	// A download that is not ready has no links; refreshing would not store
	// it, so it must not trigger an update on every cycle.
	if storedPlacement().NeedsUpdate(remoteTorrent("1", false)) {
		t.Fatal("linkless remote file triggered an update")
	}
}

func TestRefreshedPlacementConverges(t *testing.T) {
	remote := remoteTorrent("1", true)
	e := &Entry{InfoHash: "h", Providers: map[string]*ProviderEntry{"torbox": storedPlacement()}}
	p := e.AddTorrentProvider(remote)
	if got := p.Files["movie.mkv"]; got == nil || got.Id != "1" || got.Link != "torbox://7/1" {
		t.Fatalf("refresh kept stale id: %+v", got)
	}
	if p.NeedsUpdate(remote) {
		t.Fatal("placement still stale after refresh")
	}
}

// TorBox listings keep one file per base name, so a torrent with
// main/movie.mkv and extras/movie.mkv can report either. That is not a
// renumber and must not replace the stored mapping.
func sameNameOtherPath() *debridTypes.Torrent {
	return &debridTypes.Torrent{
		Id: "7", Debrid: "torbox", Status: debridTypes.TorrentStatusDownloaded,
		Files: map[string]debridTypes.File{
			"movie.mkv": {Id: "5", Name: "movie.mkv", Size: 10, Path: "Pack/extras/movie.mkv", Link: "torbox://7/5"},
			"notes.txt": {Id: "6", Name: "notes.txt", Size: 1, Path: "Pack/notes.txt", Link: "torbox://7/6"},
		},
	}
}

func mainPlacement() *ProviderEntry {
	return &ProviderEntry{
		Provider: "torbox", ID: "7", Status: debridTypes.TorrentStatusDownloaded,
		Files: map[string]*ProviderFile{
			"movie.mkv": {Id: "0", Link: "torbox://7/0", Path: "Pack/main/movie.mkv"},
			"notes.txt": {Id: "1", Link: "torbox://7/1", Path: "Pack/notes.txt"},
		},
	}
}

func TestNeedsUpdateIgnoresSameNameAtAnotherPath(t *testing.T) {
	p := mainPlacement()
	delete(p.Files, "notes.txt")
	if p.NeedsUpdate(sameNameOtherPath()) {
		t.Fatal("a same-named file at another path was treated as a renumber")
	}
}

func TestRefreshKeepsMappingWhenSameNameIsAmbiguous(t *testing.T) {
	// notes.txt really was renumbered, which triggers the refresh; the
	// ambiguous movie.mkv mapping must survive it.
	remote := sameNameOtherPath()
	e := &Entry{InfoHash: "h", Providers: map[string]*ProviderEntry{"torbox": mainPlacement()}}
	if !e.Providers["torbox"].NeedsUpdate(remote) {
		t.Fatal("renumbered notes.txt not detected")
	}
	p := e.AddTorrentProvider(remote)
	if got := p.Files["movie.mkv"]; got.Id != "0" || got.Path != "Pack/main/movie.mkv" {
		t.Fatalf("ambiguous mapping replaced: %+v", got)
	}
	if got := p.Files["notes.txt"]; got.Id != "6" {
		t.Fatalf("renumbered file kept stale id: %+v", got)
	}
	if p.NeedsUpdate(remote) {
		t.Fatal("placement keeps refreshing")
	}
}
