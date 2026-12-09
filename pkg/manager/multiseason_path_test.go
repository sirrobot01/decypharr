package manager

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestMultiSeasonParentFolderHoldsEverySeason(t *testing.T) {
	config.SetConfigPath(t.TempDir())
	mountPath := t.TempDir()
	parent := &storage.Entry{
		Name:     "Fallout (S01-S02) 1080p",
		Category: "sonarr",
		SavePath: filepath.Join(t.TempDir(), "sonarr"),
	}
	fileNames := []string{"Fallout.S01E01.mkv", "Fallout.S02E01.mkv"}
	seasons := make([]SeasonInfo, 0, len(fileNames))
	for i, name := range fileNames {
		if err := os.WriteFile(filepath.Join(mountPath, name), []byte("media"), 0o644); err != nil {
			t.Fatal(err)
		}
		seasons = append(seasons, SeasonInfo{
			SeasonNumber: i + 1,
			Name:         fmt.Sprintf("Fallout (S%02d) 1080p", i+1),
			InfoHash:     fmt.Sprintf("season-%d", i+1),
			Files:        []*storage.File{{Name: name}},
		})
	}

	downloader := &Downloader{logger: zerolog.Nop()}
	for _, season := range convertToMultiSeason(parent, seasons) {
		dir := season.DownloadPath()
		if err := os.MkdirAll(dir, os.ModePerm); err != nil {
			t.Fatal(err)
		}
		files := make([]*storage.File, 0, len(season.Files))
		for _, file := range season.Files {
			files = append(files, file)
		}
		if _, err := downloader.createSymlinksWhenMountFilesAppear(context.Background(), season, files, mountPath, dir); err != nil {
			t.Fatalf("create symlinks: %v", err)
		}
	}

	// The Arr is given the parent's path, so it has to exist and hold both seasons.
	if _, err := os.Stat(parent.DownloadPath()); err != nil {
		t.Fatalf("parent folder reported to the Arr does not exist: %v", err)
	}
	found := map[string]bool{}
	err := filepath.WalkDir(parent.DownloadPath(), func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			found[entry.Name()] = true
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk parent folder: %v", err)
	}
	for _, name := range fileNames {
		if !found[name] {
			t.Errorf("%s is not under the parent folder %s", name, parent.DownloadPath())
		}
	}
}
