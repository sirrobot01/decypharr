package parser

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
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
		NewArticleBroker(manager, maxConcurrent, defaultArticleBodyCacheBytes),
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

	// Parse each group (with deferred archive option)
	files, groupErr := p.processFileGroups(ctx, groups, nzb.Password)
	if groupErr != nil {
		return nil, groupErr
	}

	if len(files) == 0 {
		return nil, fmt.Errorf("no valid files found in NZB")
	}

	cfg := config.Get()

	// Change file name if there's only one file
	hasOneFile := len(files) == 1
	skippedFiles := 0
	var skippedErr error
	// Calculate total Size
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
		if err != nil {
			p.logger.Warn().Err(err).Str("group", (*g).BaseName).Msg("Failed to process file group")
			return groupResult{err: fmt.Errorf("process file group %q: %w", (*g).BaseName, err)}
		}
		return groupResult{files: files}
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
		return nil, errors.Join(groupErrors...)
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

	// If first and last are the same file, only need one fetch
	sameFile := len(group.Files) == 1

	type headerResult struct {
		data *nntp.YencMetadata
		err  error
	}

	// Fetch both headers in parallel
	firstCh := make(chan headerResult, 1)
	lastCh := make(chan headerResult, 1)

	go func() {
		data, err := fetchFileHeader(ctx, p.source, firstFile)
		firstCh <- headerResult{data, err}
	}()

	if !sameFile {
		go func() {
			data, err := fetchFileHeader(ctx, p.source, lastFile)
			lastCh <- headerResult{data, err}
		}()
	}

	// Wait for first result
	var firstResult headerResult
	select {
	case firstResult = <-firstCh:
	case <-ctx.Done():
		return ctx.Err()
	}

	if firstResult.err != nil {
		return fmt.Errorf("failed to fetch first segment header: %w", firstResult.err)
	}
	yencData := firstResult.data
	if yencData == nil {
		return fmt.Errorf("first segment header for group %s contained no yEnc metadata", group.BaseName)
	}
	p.recordFileMetadata(group, firstFile, yencData)

	// Update the group's filename if the header provides a better one
	// This fixes issues where the group name is based on a small .nzb file or similar
	if yencData.Name != "" && group.Type == storage.NZBFileTypeMedia {
		// Only update if it looks like a valid filename
		cleanName := utils.RemoveInvalidChars(yencData.Name)
		if cleanName != "" {
			group.ActualFilename = cleanName
		}
	}

	segmentSize := decodedPartSize(yencData)
	fileSize := yencData.Size

	// get last file size
	var lastFileSize int64
	if sameFile {
		lastFileSize = fileSize
	} else {
		var lastResult headerResult
		select {
		case lastResult = <-lastCh:
		case <-ctx.Done():
			return ctx.Err()
		}

		if lastResult.err != nil {
			return fmt.Errorf("failed to fetch last segment header: %w", lastResult.err)
		}
		if lastResult.data == nil {
			return fmt.Errorf("last segment header for group %s contained no yEnc metadata", group.BaseName)
		}
		p.recordFileMetadata(group, lastFile, lastResult.data)
		lastFileSize = lastResult.data.Size
	}

	group.metadata = &fileAnalysisResult{
		fileSize:     fileSize,
		lastFileSize: lastFileSize,
		segmentSize:  segmentSize,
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

	// Sort files for consistent ordering
	sort.Slice(group.Files, func(i, j int) bool {
		return group.Files[i].Number < group.Files[j].Number
	})

	// Determine extension
	ext := determineExtension(group)
	if ext == "" {
		ext = filepath.Ext(group.ActualFilename)
	}
	if ext == "" {
		return nil
	}

	name := group.BaseName + ext

	file := &storage.NZBFile{
		Name:     name,
		Groups:   getGroupsList(group.Groups),
		Segments: []storage.NZBSegment{},
		Password: password,
		FileType: group.Type,
	}

	currentOffset := int64(0)
	for index, nzbFile := range group.Files {
		totalSize, segments := getNZBSegments(index, nzbFile, group)
		if len(segments) == 0 && len(nzbFile.Segments) > 0 {
			// getNZBSegments rejected the sub-file (missing/duplicate segment
			// numbers). Silently dropping it would splice a hole into the
			// middle of the merged stream; fail the whole file instead.
			p.logger.Warn().
				Str("group", group.BaseName).
				Str("file", nzbFile.Filename).
				Msg("Incomplete or inconsistent segment numbering; rejecting media file")
			return nil
		}
		// getNZBSegments describes offsets within one raw posted file. A
		// logical media group can concatenate multiple posted files, so rebase
		// the logical output offsets for each appended file.
		for i := range segments {
			segments[i].StartOffset += currentOffset
			segments[i].EndOffset += currentOffset
		}
		file.Segments = append(file.Segments, segments...)
		currentOffset += totalSize
	}
	file.Size = currentOffset
	return file
}

func getGroupsList(groups map[string]struct{}) []string {
	result := make([]string, 0, len(groups))
	for g := range groups {
		result = append(result, g)
	}
	sort.Strings(result)
	return result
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

func determineExtension(group *FileGroup) string {
	// Try to determine extension from filenames
	for _, file := range group.Files {
		ext := filepath.Ext(file.Filename)
		if ext != "" {
			return ext
		}
	}
	return ""
}
