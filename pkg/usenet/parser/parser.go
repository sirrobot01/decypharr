package parser

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sourcegraph/conc/iter"
	"golang.org/x/sync/errgroup"
)

// NZBParser identifies and processes files in NZB manifests.
type NZBParser struct {
	logger        zerolog.Logger
	source        ArticleSource
	maxConcurrent int // Max concurrent connections
}

// NewParser creates an NZB parser with a connection manager.
func NewParser(manager *nntp.Client, maxConcurrent int, logger zerolog.Logger) *NZBParser {
	return NewParserWithSource(
		newArticleBroker(nntpArticleBackend{manager: manager}, maxConcurrent, defaultArticleBodyCacheBytes),
		maxConcurrent,
		logger,
	)
}

// NewParserWithSource creates a parser with an explicit article source.
func NewParserWithSource(source ArticleSource, maxConcurrent int, logger zerolog.Logger) *NZBParser {
	if maxConcurrent <= 0 {
		maxConcurrent = 1
	}
	return &NZBParser{
		logger:        logger,
		source:        source,
		maxConcurrent: maxConcurrent,
	}
}

// Metrics returns cumulative article observation metrics for this analyzer.
func (p *NZBParser) Metrics() ArticleMetrics {
	if p == nil || p.source == nil {
		return ArticleMetrics{}
	}
	return p.source.Metrics()
}

// FilterUnobserved returns message IDs whose availability has not already
// been proven by parser BODY or STAT observations.
func (p *NZBParser) FilterUnobserved(messageIDs []string) []string {
	if p == nil || p.source == nil || len(messageIDs) == 0 {
		return messageIDs
	}
	result := make([]string, 0, len(messageIDs))
	for _, messageID := range messageIDs {
		if !p.source.IsAvailable(messageID) {
			result = append(result, messageID)
		}
	}
	return result
}

func (p *NZBParser) Parse(ctx context.Context, filename string, content []byte) (nzb *storage.NZB, groups map[string]*FileGroup, err error) {
	ctx = withSlots(ctx, p.maxConcurrent)
	// Recover from panics to prevent crashes
	defer func() {
		if r := recover(); r != nil {
			p.logger.Error().Interface("panic", r).Str("filename", filename).Msg("Panic recovered in Parse")
			err = fmt.Errorf("parse panic: %v", r)
		}
	}()

	raw, err := manifest.Decode(bytes.NewReader(content))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse NZB content: %w", err)
	}

	// Create base NZB structure
	nzb = &storage.NZB{
		ID:       uuid.New().String(),
		Files:    []storage.NZBFile{},
		Status:   "parsed",
		Name:     determineNZBName(filename, raw.Metadata),
		Title:    raw.Metadata["title"],
		Password: raw.Metadata["password"],
	}
	// Group files by base Name and type
	fileGroups := p.groupFiles(ctx, raw.Files)

	if len(fileGroups) == 0 {
		return nil, nil, fmt.Errorf("no valid file groups found in NZB")
	}

	err = p.probeContentAvailability(ctx, fileGroups, p.source.Stat)
	if err != nil {
		return nil, fileGroups, err
	}

	return nzb, fileGroups, nil
}

type statArticleFunc func(context.Context, string) error

// probeContentAvailability tries one representative article from each content
// group. Operational failures stop immediately; definitively missing articles
// are accumulated so another group can still prove the post is available.
func (p *NZBParser) probeContentAvailability(
	ctx context.Context,
	groups map[string]*FileGroup,
	stat statArticleFunc,
) error {
	groupNames := make([]string, 0, len(groups))
	for name := range groups {
		groupNames = append(groupNames, name)
	}
	sort.Strings(groupNames)

	var missing []error
	probed := 0
	for _, name := range groupNames {
		group := groups[name]
		if group == nil || len(group.Files) == 0 || len(group.Files[0].Segments) == 0 {
			continue
		}
		if group.articleObserved {
			return nil
		}
		segment := group.Files[0].Segments[0]
		probed++
		if err := stat(ctx, segment.MessageID); err != nil {
			filename := group.ActualFilename
			if filename == "" {
				filename = group.BaseName
			}
			detail := fmt.Errorf("failed to stat segment %s <%s>: %w", filename, segment.MessageID, err)
			if nntp.IsArticleNotFoundError(err) {
				missing = append(missing, detail)
				continue
			}
			return detail
		}
		return nil
	}

	if probed == 0 {
		return fmt.Errorf("no segments available to stat in NZB")
	}
	return fmt.Errorf("%w: no sampled content article is available: %w", customerror.UsenetSegmentMissingError, errors.Join(missing...))
}

func (p *NZBParser) Process(ctx context.Context, nzb *storage.NZB, groups map[string]*FileGroup) (result *storage.NZB, err error) {
	ctx = withSlots(ctx, p.maxConcurrent)
	// Recover from panics to prevent crashes
	defer func() {
		if r := recover(); r != nil {
			p.logger.Error().Interface("panic", r).Str("nzb", nzb.Name).Msg("Panic recovered in Process")
			err = fmt.Errorf("process panic: %v", r)
		}
	}()

	files, groupErr := p.processFileGroups(ctx, groups, nzb.Password)
	if groupErr != nil {
		return nil, groupErr
	}
	files = p.dropDuplicateNames(nzb.Name, files)

	if len(files) == 0 {
		return nil, fmt.Errorf("no valid files found in NZB")
	}

	cfg := config.Get()

	// Change file name if there's only one file
	hasOneFile := len(files) == 1
	skippedFiles := 0
	var skippedErr error
	for _, file := range files {
		if hasOneFile {
			// Only append extension if NZB name doesn't already have the same extension
			fileExt := filepath.Ext(file.Name)
			nzbExt := filepath.Ext(nzb.Name)
			if fileExt != "" && !strings.EqualFold(nzbExt, fileExt) {
				file.Name = nzb.Name + fileExt
			} else {
				file.Name = nzb.Name
			}
		}
		if err := cfg.ValidateFileAllowed(file.Name, file.Size); err != nil {
			skippedFiles++
			skippedErr = err
			continue
		}
		nzb.TotalSize += file.Size
		file.NzbID = nzb.ID
		nzb.Files = append(nzb.Files, file)
	}
	if skippedFiles > 0 {
		p.logger.Info().Err(skippedErr).Int("skipped_files", skippedFiles).Str("nzb", nzb.Name).Msg("Some files were skipped due to size or extension restrictions")
	}
	if len(nzb.Files) == 0 {
		if skippedFiles > 0 {
			return nil, fmt.Errorf("all files were skipped due to size or extension restrictions(error %v)", skippedErr)
		}
		return nil, fmt.Errorf("no valid files found in NZB after processing")
	}
	return nzb, nil
}

func (p *NZBParser) processFileGroups(ctx context.Context, groups map[string]*FileGroup, password string) ([]storage.NZBFile, error) {
	// Processing sets per-run metadata, so it works on copies.
	fileGroups := make([]*FileGroup, 0, len(groups))
	for _, g := range groups {
		if len(g.Files) > 0 {
			c := *g
			fileGroups = append(fileGroups, &c)
		}
	}
	sortFileGroups(fileGroups)

	// Network reads are bounded per NZB by the article broker's slots, so
	// this is the only level of fan-out.
	type groupResult struct {
		files []*storage.NZBFile
		err   error
	}
	mapper := iter.Mapper[*FileGroup, groupResult]{MaxGoroutines: p.maxConcurrent}
	results := mapper.Map(fileGroups, func(g **FileGroup) groupResult {
		files, err := p.processFileGroup(ctx, *g, password)
		return groupResult{files: files, err: err}
	})

	// Never silently omit a supported group: an invalid volume map or missing
	// archive input must remain visible to the caller (and later repair path).
	var files []storage.NZBFile
	var groupErrors []error
	for _, result := range results {
		if result.err != nil {
			groupErrors = append(groupErrors, result.err)
			continue
		}
		for _, f := range result.files {
			files = append(files, *f)
		}
	}
	if len(groupErrors) > 0 {
		// Obfuscated posts fail group by group for one reason, so each reason
		// is reported once.
		var causes []error
		seen := make(map[string]bool)
		for _, err := range groupErrors {
			if !seen[err.Error()] {
				seen[err.Error()] = true
				causes = append(causes, err)
			}
		}
		return nil, fmt.Errorf("%d of %d file groups failed: %w", len(groupErrors), len(fileGroups), errors.Join(causes...))
	}
	return files, nil
}

func (p *NZBParser) processFileGroup(ctx context.Context, group *FileGroup, password string) ([]*storage.NZBFile, error) {
	if err := p.enrichGroupWithFileInfo(ctx, group); err != nil {
		return nil, err
	}
	switch group.Type {
	case storage.NZBFileTypeMedia:
		file := p.processMediaFile(group, password)
		if file == nil {
			return nil, fmt.Errorf("media group has no usable file")
		}
		return []*storage.NZBFile{file}, nil
	case storage.NZBFileTypeRar, storage.NZBFileTypeSevenZip, storage.NZBFileTypeZip:
		return p.processArchive(ctx, group, password)
	default:
		return nil, fmt.Errorf("unsupported file type: %v", group.Type)
	}
}

func (p *NZBParser) enrichGroupWithFileInfo(ctx context.Context, group *FileGroup) error {
	// Archive volumes go in volume order: the last volume is the short one,
	// and every volume without a header of its own is sized like the first.
	slices.SortFunc(group.Files, func(a, b manifest.File) int {
		return cmp.Or(
			cmp.Compare(volumeOrder(a.Filename), volumeOrder(b.Filename)),
			cmp.Compare(a.Number, b.Number),
			cmp.Compare(a.Filename, b.Filename),
		)
	})

	firstFile := group.Files[0]
	// Find the file with the most segments to use as the reference for segment size
	// This avoids issues where the first file is a small NFO/NZB with different characteristics
	maxSegments := 0
	for _, f := range group.Files {
		if len(f.Segments) > maxSegments {
			maxSegments = len(f.Segments)
			firstFile = f
		}
	}

	if len(firstFile.Segments) == 0 {
		return fmt.Errorf("no Segments in reference file of group %s", group.BaseName)
	}
	lastFile := group.Files[len(group.Files)-1]

	// Every volume is sized like the reference unless its segment count
	// differs. Posters often split a shorter first volume, so such volumes
	// and the last one get their own header.
	fetch := []manifest.File{firstFile}
	for _, f := range group.Files {
		key := fileMetaKey(f)
		if key != fileMetaKey(firstFile) && (key == fileMetaKey(lastFile) || len(f.Segments) != len(firstFile.Segments)) {
			fetch = append(fetch, f)
		}
	}
	headers := make([]*nntp.YencMetadata, len(fetch))
	g, gctx := errgroup.WithContext(ctx)
	for i, f := range fetch {
		g.Go(func() error {
			data, err := fetchFileHeaderPrefix(gctx, p.source, f, metadataOnly)
			if err != nil {
				return fmt.Errorf("fetch header of %q: %w", f.Filename, err)
			}
			if data == nil {
				return fmt.Errorf("header of %q has no yEnc metadata", f.Filename)
			}
			headers[i] = data
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i, f := range fetch {
		p.recordFileMetadata(group, f, headers[i])
	}

	yencData := headers[0]
	if yencData.Name != "" && group.Type == storage.NZBFileTypeMedia {
		if cleanName := utils.RemoveInvalidChars(yencData.Name); cleanName != "" {
			group.ActualFilename = cleanName
		}
	}
	lastFileSize := yencData.Size
	if i := slices.IndexFunc(fetch, func(f manifest.File) bool { return fileMetaKey(f) == fileMetaKey(lastFile) }); i >= 0 {
		lastFileSize = headers[i].Size
	}
	group.metadata = &fileAnalysisResult{
		fileSize:     yencData.Size,
		lastFileSize: lastFileSize,
		segmentSize:  decodedPartSize(yencData),
		lastFileKey:  fileMetaKey(lastFile),
	}
	return nil
}

func (p *NZBParser) recordFileMetadata(group *FileGroup, file manifest.File, data *nntp.YencMetadata) {
	if group == nil || data == nil {
		return
	}
	segmentSize := decodedPartSize(data)
	key := fileMetaKey(file)
	if key != "" {
		if group.fileMeta == nil {
			group.fileMeta = make(map[string]filePartMeta)
		}
		meta := group.fileMeta[key]
		if data.Size > 0 {
			meta.fileSize = data.Size
		}
		if segmentSize > 0 {
			meta.segmentSize = segmentSize
		}
		if data.Part > 0 {
			meta.partNumber = data.Part
		}
		if data.Begin > 0 {
			meta.partBegin = data.Begin
		}
		group.fileMeta[key] = meta
	}
}

// Process regular media files
func (p *NZBParser) processMediaFile(group *FileGroup, password string) *storage.NZBFile {
	if len(group.Files) == 0 {
		return nil
	}

	slices.SortFunc(group.Files, func(a, b manifest.File) int {
		return cmp.Compare(a.Number, b.Number)
	})

	ext := filepath.Ext(group.ActualFilename)
	if i := slices.IndexFunc(group.Files, func(f manifest.File) bool { return filepath.Ext(f.Filename) != "" }); i >= 0 {
		ext = filepath.Ext(group.Files[i].Filename)
	}
	if ext == "" {
		return nil
	}

	name := group.BaseName + ext

	file := &storage.NZBFile{
		Name:     name,
		Groups:   slices.Sorted(maps.Keys(group.Groups)),
		Segments: []storage.NZBSegment{},
		Password: password,
		FileType: group.Type,
	}

	// Posted files of one media group share a base name. They are copies of
	// the same video (a repost, or the same release posted twice), never parts
	// of one: joining them serves a file that runs on into a second copy.
	// Serve the most complete copy.
	best := 0
	for i, f := range group.Files {
		if len(f.Segments) > len(group.Files[best].Segments) {
			best = i
		}
	}
	if len(group.Files) > 1 {
		p.logger.Warn().
			Str("group", group.BaseName).
			Int("posted_files", len(group.Files)).
			Msg("Media group holds several posted copies; serving one")
	}
	totalSize, segments := getNZBSegments(best, group.Files[best], group)
	if len(segments) == 0 {
		// getNZBSegments rejected the file (missing/duplicate segment
		// numbers); serving it would leave a hole in the stream.
		p.logger.Warn().
			Str("group", group.BaseName).
			Str("file", group.Files[best].Filename).
			Msg("Incomplete or inconsistent segment numbering; rejecting media file")
		return nil
	}
	file.Segments = segments
	file.Size = totalSize
	return file
}

func determineNZBName(filename string, meta map[string]string) string {
	// Prefer filename if it exists
	if filename != "" {
		filename = strings.TrimSuffix(filename, filepath.Ext(filename))
	} else if name := meta["Name"]; name != "" {
		filename = name
	} else if title := meta["title"]; title != "" {
		filename = title
	}
	return utils.RemoveInvalidChars(filename)
}

// dropDuplicateNames drops a second copy of a file: same name and same size.
// A release that posts a video both plainly and inside an archive yields two
// such files; the plain one is kept, as it maps straight onto its articles.
// Files that only share a name are left alone.
func (p *NZBParser) dropDuplicateNames(nzbName string, files []storage.NZBFile) []storage.NZBFile {
	type key struct {
		name string
		size int64
	}
	keep := make(map[key]int, len(files))
	for i, f := range files {
		k := key{strings.ToLower(f.Name), f.Size}
		j, seen := keep[k]
		if !seen {
			keep[k] = i
			continue
		}
		if files[j].FileType != storage.NZBFileTypeMedia && f.FileType == storage.NZBFileTypeMedia {
			keep[k] = i
		}
	}
	if len(keep) == len(files) {
		return files
	}
	out := make([]storage.NZBFile, 0, len(keep))
	for i, f := range files {
		if keep[key{strings.ToLower(f.Name), f.Size}] == i {
			out = append(out, f)
			continue
		}
		p.logger.Info().
			Str("nzb", nzbName).
			Str("file", f.Name).
			Str("type", string(f.FileType)).
			Msg("Dropping a second copy of a file")
	}
	return out
}
