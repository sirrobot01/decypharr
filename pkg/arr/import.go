package arr

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type ImportResponseSchema struct {
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
	FolderName   string `json:"folderName"`
	Name         string `json:"name"`
	Size         int    `json:"size"`
	Series       struct {
		Id int `json:"id"`
	} `json:"series"`
	Movie struct {
		Id int `json:"id"`
	} `json:"movie"`
	SeasonNumber int `json:"seasonNumber"`
	Episodes     []struct {
		Id int `json:"id"`
	} `json:"episodes"`
	ReleaseGroup string          `json:"releaseGroup"`
	Quality      json.RawMessage `json:"quality"`
	Languages    []struct {
		Id   int    `json:"id"`
		Name string `json:"name"`
	} `json:"languages"`
	CustomFormats     []any  `json:"customFormats"`
	CustomFormatScore int    `json:"customFormatScore"`
	IndexerFlags      int    `json:"indexerFlags"`
	ReleaseType       string `json:"releaseType"`
	Rejections        []struct {
		Reason string `json:"reason"`
		Type   string `json:"type"`
	} `json:"rejections"`
	Id    int       `json:"id"`
	Added time.Time `json:"added,omitzero"`
}

type ManualImportFile struct {
	DownloadId   string          `json:"downloadId"`
	FolderName   string          `json:"folderName"`
	Path         string          `json:"path"`
	MovieId      int             `json:"movieId,omitzero"`
	SeriesId     int             `json:"seriesId,omitzero"`
	SeasonNumber int             `json:"seasonNumber,omitzero"`
	EpisodeIds   []int           `json:"episodeIds,omitempty"`
	Quality      json.RawMessage `json:"quality"`
	Languages    []struct {
		Id   int    `json:"id"`
		Name string `json:"name"`
	} `json:"languages"`
	ReleaseGroup      string `json:"releaseGroup"`
	CustomFormats     []any  `json:"customFormats"`
	CustomFormatScore int    `json:"customFormatScore"`
	IndexerFlags      int    `json:"indexerFlags"`
	ReleaseType       string `json:"releaseType,omitempty"`
	Rejections        []struct {
		Reason string `json:"reason"`
		Type   string `json:"type"`
	} `json:"rejections"`
}

// ManualImport asks the Arr to import a finished download it did not pick up.
func (s *Service) ManualImport(ctx context.Context, name, downloadID string) error {
	instance, err := s.instance(name)
	if err != nil {
		return err
	}

	var candidates []ImportResponseSchema
	query := url.Values{"downloadId": {downloadID}}
	resp, err := s.do(ctx, s.slowReads, instance, http.MethodGet, "api/v3/manualimport?"+query.Encode(), nil, decodeResponseInto(&candidates))
	if err != nil {
		return fmt.Errorf("manual import lookup: %w", err)
	}
	if err := expectStatus(resp, http.StatusOK); err != nil {
		return fmt.Errorf("manual import lookup: %w", err)
	}
	if len(candidates) == 0 {
		return fmt.Errorf("manual import: no files found for download %q", downloadID)
	}

	files := make([]ManualImportFile, 0, len(candidates))
	for _, candidate := range candidates {
		if instance.Type == Radarr && candidate.Movie.Id <= 0 {
			return fmt.Errorf("manual import: no movie matched for %q", candidate.Path)
		}
		// Sonarr lists every file in the download, including ones it could not
		// match to an episode (an extra episode, a sample). Sending one of those
		// with no episode IDs throws in Sonarr's ManualImport command after the
		// files before it are imported, so the download never completes and the
		// next cleanup imports those files again.
		if instance.Type == Sonarr && (candidate.Series.Id <= 0 || len(candidate.Episodes) == 0) {
			s.logger.Warn().
				Str("arr", name).
				Str("download_id", downloadID).
				Str("path", candidate.Path).
				Str("reason", candidateRejections(candidate)).
				Msg("Manual import: skipping a file the arr did not match to an episode")
			continue
		}
		if len(candidate.Quality) == 0 || string(candidate.Quality) == "null" {
			return fmt.Errorf("manual import: no quality returned for %q", candidate.Path)
		}
		episodeIDs := make([]int, 0, len(candidate.Episodes))
		for _, episode := range candidate.Episodes {
			episodeIDs = append(episodeIDs, episode.Id)
		}
		files = append(files, ManualImportFile{
			DownloadId:        downloadID,
			Path:              candidate.Path,
			FolderName:        candidate.FolderName,
			MovieId:           candidate.Movie.Id,
			SeriesId:          candidate.Series.Id,
			SeasonNumber:      candidate.SeasonNumber,
			EpisodeIds:        episodeIDs,
			Quality:           candidate.Quality,
			Languages:         candidate.Languages,
			ReleaseGroup:      candidate.ReleaseGroup,
			CustomFormats:     candidate.CustomFormats,
			CustomFormatScore: candidate.CustomFormatScore,
			IndexerFlags:      candidate.IndexerFlags,
			ReleaseType:       candidate.ReleaseType,
			Rejections:        candidate.Rejections,
		})
	}

	if len(files) == 0 {
		return fmt.Errorf("manual import: no file in download %q matched an episode", downloadID)
	}

	_, err = s.command(ctx, instance, struct {
		Name       string             `json:"name"`
		Files      []ManualImportFile `json:"files"`
		ImportMode string             `json:"importMode"`
	}{Name: "ManualImport", Files: files, ImportMode: "copy"})
	if err != nil {
		return fmt.Errorf("manual import: %w", err)
	}
	return nil
}

// candidateRejections joins the reasons the arr gave for rejecting a file.
func candidateRejections(candidate ImportResponseSchema) string {
	reasons := make([]string, 0, len(candidate.Rejections))
	for _, rejection := range candidate.Rejections {
		reasons = append(reasons, rejection.Reason)
	}
	if len(reasons) == 0 {
		return "no episode matched"
	}
	return strings.Join(reasons, "; ")
}
