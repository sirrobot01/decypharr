package parser

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/internal/utils"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sourcegraph/conc/iter"
)

var (
	// defaultMaxSnippetSize is used for content-type detection via magic bytes.
	// TS sync-byte check at offset 188 is the deepest we go, so 512 bytes is ample.
	defaultMaxSnippetSize = 512
	// metadataOnly requests the yEnc header (name/size/offsets) without any
	// decoded payload — the connection is drained and returned to the pool.
	metadataOnly = 0
)

var (
	rarMainPattern       = regexp.MustCompile(`\.rar$`)
	rarPartPattern       = regexp.MustCompile(`(?:\.r\d{2,3}|\.[s-y]\d{2})$`) // .r00..r999, then .s00 etc.; .zNN is ZIP
	rarVolumePattern     = regexp.MustCompile(`\.part(\d+)\.rar$`)
	ignoreExtensions     = []string{".sfv", ".nfo", ".jpg", ".png", ".txt", ".srt", ".idx", ".sub", ".par2"}
	sevenZMainPattern    = regexp.MustCompile(`\.7z$`)
	sevenZPartPattern    = regexp.MustCompile(`\.7z\.(\d{3})$`)
	zipPartPattern       = regexp.MustCompile(`\.z\d{2,3}$`)
	extWithNumberPattern = regexp.MustCompile(`\.[^ "\.]*\.\d+$`)
	partPattern          = regexp.MustCompile(`(?i)\.part\d+\.[^ "\.]*$`)
	regularExtPattern    = regexp.MustCompile(`\.[^ "\.]*$`)
)

type fileAnalysisResult struct {
	fileSize     int64 // Total decoded size of the NZB file entry.
	lastFileSize int64 // Total decoded size of the last NZB file entry in the group.
	segmentSize  int64 // Decoded size of a single yEnc part/segment.
	lastFileKey  string
}

type contentResult struct {
	file            manifest.File
	fileType        storage.NZBFileType
	actualFilename  string
	articleObserved bool
	fileSize        int64 // decoded size of the part (from yEnc), if available
	segmentSize     int64 // decoded size of a segment (from yEnc), if available
	partNumber      int64 // yEnc part number, if available
	partBegin       int64 // yEnc begin offset, if available
}

type filePartMeta struct {
	fileSize    int64
	segmentSize int64
	partNumber  int64
	partBegin   int64
}

type FileGroup struct {
	BaseName        string
	ActualFilename  string
	Type            storage.NZBFileType
	Files           []manifest.File
	metadata        *fileAnalysisResult
	fileMeta        map[string]filePartMeta
	Groups          map[string]struct{}
	articleObserved bool
}

func (f *FileGroup) getMetadata() *fileAnalysisResult {
	if f.metadata != nil {
		return f.metadata
	}
	// Heuristic: assume segment is ~97% of reported bytes (yEnc overhead)
	if len(f.Files) == 0 || len(f.Files[0].Segments) == 0 {
		return &fileAnalysisResult{}
	}

	metadata := &fileAnalysisResult{}
	reportedBytes := f.Files[0].Segments[0].Bytes
	if reportedBytes <= 0 {
		reportedBytes = 750000 // Default 750KB segment
	}
	metadata.segmentSize = int64(float64(reportedBytes) * 0.97)
	if metadata.segmentSize <= 0 {
		metadata.segmentSize = reportedBytes
	}
	metadata.fileSize = metadata.segmentSize * int64(len(f.Files[0].Segments))
	metadata.lastFileSize = metadata.segmentSize * int64(len(f.Files[len(f.Files)-1].Segments))
	f.metadata = metadata
	return f.metadata
}

func (p *NZBParser) groupFiles(ctx context.Context, files []manifest.File) map[string]*FileGroup {
	// Assign XML document order as Number for files with uniform Number values.
	// This preserves upload order for obfuscated archives where the subject
	// line doesn't contain file number patterns like [X/Y].
	if len(files) > 1 {
		allSameNumber := true
		firstNum := files[0].Number
		for _, f := range files[1:] {
			if f.Number != firstNum {
				allSameNumber = false
				break
			}
		}
		if allSameNumber {
			for i := range files {
				files[i].Number = i + 1
			}
		}
	}

	var unknownFiles []manifest.File
	var allFiles []contentResult

	for _, file := range files {
		if len(file.Segments) == 0 {
			continue
		}

		fileType := p.detectFileType(file.Filename)
		if fileType == storage.NZBFileTypeIgnore {
			continue
		}

		if fileType == storage.NZBFileTypeUnknown {
			unknownFiles = append(unknownFiles, file)
		} else {
			allFiles = append(allFiles, contentResult{
				file:           file,
				fileType:       fileType,
				actualFilename: file.Filename,
			})
		}
	}

	unknownResults := p.batchDetectContentTypes(ctx, unknownFiles)

	// Only detected, supported content proceeds to logical grouping.
	for _, result := range unknownResults {
		if result.fileType != storage.NZBFileTypeUnknown && result.fileType != storage.NZBFileTypeIgnore {
			allFiles = append(allFiles, result)
		}
	}

	groups := p.groupProcessedFiles(allFiles)
	p.claimArchiveVolumes(ctx, groups, unknownResults)

	// Merge obfuscated RAR groups - when subjects are random strings,
	// each RAR volume gets its own group. This merges them back together.
	groups = p.mergeObfuscatedRarGroups(groups)

	return groups
}

func (p *NZBParser) batchDetectContentTypes(ctx context.Context, unknownFiles []manifest.File) []contentResult {
	if len(unknownFiles) == 0 {
		return nil
	}
	mapper := iter.Mapper[manifest.File, contentResult]{
		MaxGoroutines: min(len(unknownFiles), p.maxConcurrent),
	}
	return mapper.Map(unknownFiles, func(f *manifest.File) contentResult {
		result, err := p.inspectFileByContent(ctx, *f)
		if err != nil {
			p.logger.Trace().
				Err(err).
				Str("file", f.Filename).
				Msg("Failed to detect file type by content")
		}
		return result
	})
}

func (p *NZBParser) groupProcessedFiles(allFiles []contentResult) map[string]*FileGroup {
	groups := make(map[string]*FileGroup)

	for _, item := range allFiles {
		if item.fileType == storage.NZBFileTypeIgnore {
			continue
		}

		// If we only got the name from yEnc, try to infer type from it.
		if item.fileType == storage.NZBFileTypeUnknown && item.actualFilename != "" {
			if detected := p.detectFileType(item.actualFilename); detected != storage.NZBFileTypeUnknown {
				item.fileType = detected
			}
		}

		var baseName string
		if item.actualFilename != "" && item.actualFilename != item.file.Filename {
			baseName = p.getBaseFilename(item.actualFilename)
		} else {
			baseName = item.file.BaseFilename
		}
		// A release can post a video plainly and an archive of it under the
		// same base name. They are different files and must not share a
		// group, or the archive volumes would be served as part of the video.
		groupKey := baseName
		if g, ok := groups[groupKey]; ok && typesConflict(g.Type, item.fileType) {
			groupKey = typedGroupKey(baseName, item.fileType)
		}

		group, exists := groups[groupKey]
		if !exists {
			group = &FileGroup{
				ActualFilename: item.actualFilename,
				BaseName:       baseName,
				Type:           item.fileType,
				Files:          []manifest.File{},
				fileMeta:       make(map[string]filePartMeta),
				Groups:         make(map[string]struct{}),
			}
			groups[groupKey] = group
		} else if group.Type == storage.NZBFileTypeUnknown && item.fileType != storage.NZBFileTypeUnknown {
			group.Type = item.fileType
		}
		if group.ActualFilename == "" && item.actualFilename != "" {
			group.ActualFilename = item.actualFilename
		}
		group.add(item)
	}

	return groups
}

// typesConflict reports whether files of types a and b cannot share a group.
// A file whose type is not known yet may still join any group.
func typesConflict(a, b storage.NZBFileType) bool {
	return a != b && a != storage.NZBFileTypeUnknown && b != storage.NZBFileTypeUnknown
}

// typedGroupKey keys a group that shares its base name with a group of
// another type.
func typedGroupKey(baseName string, t storage.NZBFileType) string {
	return baseName + "\x00" + string(t)
}

// add puts a posted file and what content detection learned about it into
// the group.
func (g *FileGroup) add(item contentResult) {
	g.articleObserved = g.articleObserved || item.articleObserved

	// Update the filename only when content detection produced one; a
	// content-detected file whose yEnc header carried no name must keep
	// its subject-derived filename (it may be the only extension source).
	if item.actualFilename != "" {
		item.file.Filename = item.actualFilename
	}

	g.Files = append(g.Files, item.file)
	for _, name := range item.file.Groups {
		g.Groups[name] = struct{}{}
	}

	if item.fileSize > 0 || item.segmentSize > 0 || item.partNumber > 0 || item.partBegin > 0 {
		if metaKey := fileMetaKey(item.file); metaKey != "" {
			meta := g.fileMeta[metaKey]
			if meta.fileSize == 0 && item.fileSize > 0 {
				meta.fileSize = item.fileSize
			}
			if meta.segmentSize == 0 && item.segmentSize > 0 {
				meta.segmentSize = item.segmentSize
			}
			if meta.partNumber == 0 && item.partNumber > 0 {
				meta.partNumber = item.partNumber
			}
			if meta.partBegin == 0 && item.partBegin > 0 {
				meta.partBegin = item.partBegin
			}
			g.fileMeta[metaKey] = meta
		}
	}
}

// fileMetaKey returns a stable key for associating per-file metadata.
func fileMetaKey(file manifest.File) string {
	if len(file.Segments) > 0 {
		return "m:" + file.Segments[0].MessageID
	}
	if file.Subject != "" {
		return "s:" + file.Subject
	}
	if file.Number > 0 {
		return fmt.Sprintf("n:%d", file.Number)
	}
	return ""
}

func sortFileGroups(groups []*FileGroup) {
	sort.Slice(groups, func(i, j int) bool {
		left, right := fileGroupOrder(groups[i]), fileGroupOrder(groups[j])
		if left != right {
			return left < right
		}
		return groups[i].BaseName < groups[j].BaseName
	})
}

func fileGroupOrder(group *FileGroup) int {
	if group == nil || len(group.Files) == 0 {
		return math.MaxInt
	}
	order := group.Files[0].Order
	for _, file := range group.Files[1:] {
		order = min(order, file.Order)
	}
	return order
}

func (p *NZBParser) getBaseFilename(filename string) string {
	if filename == "" {
		return ""
	}
	cleaned := strings.Trim(filename, `" -`)
	if partPattern.MatchString(cleaned) {
		return partPattern.ReplaceAllString(cleaned, "")
	}
	// Extensions with numbers like .7z.001
	if extWithNumberPattern.MatchString(cleaned) {
		return extWithNumberPattern.ReplaceAllString(cleaned, "")
	}
	if regularExtPattern.MatchString(cleaned) {
		return regularExtPattern.ReplaceAllString(cleaned, "")
	}
	return cleaned
}

func (p *NZBParser) detectFileType(filename string) storage.NZBFileType {
	lower := strings.ToLower(filename)
	switch {
	case utils.IsMediaFile(lower):
		return storage.NZBFileTypeMedia
	case rarMainPattern.MatchString(lower) || rarPartPattern.MatchString(lower):
		return storage.NZBFileTypeRar
	case sevenZMainPattern.MatchString(lower) || sevenZPartPattern.MatchString(lower):
		return storage.NZBFileTypeSevenZip
	case strings.HasSuffix(lower, ".zip") || zipPartPattern.MatchString(lower):
		return storage.NZBFileTypeZip
	case strings.HasSuffix(lower, ".tar") || strings.HasSuffix(lower, ".gz") || strings.HasSuffix(lower, ".bz2"):
		return storage.NZBFileTypeUnknown
	}
	for _, ext := range ignoreExtensions {
		if strings.HasSuffix(lower, ext) {
			return storage.NZBFileTypeIgnore
		}
	}
	return storage.NZBFileTypeUnknown
}

// volumeOrder returns a sort key that puts the volumes of a RAR, 7z or ZIP
// set in order: .rar or .part01.rar, then .r00 … .r99, .s00 …; .7z.001 …;
// .z01 … then .zip. Unknown names sort last, so obfuscated volumes fall back
// to the tie-breaker.
func volumeOrder(name string) int {
	lower := strings.ToLower(name)
	if m := rarVolumePattern.FindStringSubmatch(lower); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	if m := sevenZPartPattern.FindStringSubmatch(lower); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	ext := filepath.Ext(lower)
	switch ext {
	case ".rar", ".7z":
		return 0
	case ".zip":
		return math.MaxInt - 1
	}
	if len(ext) < 4 {
		return math.MaxInt
	}
	n, err := strconv.Atoi(ext[2:])
	if err != nil {
		return math.MaxInt
	}
	switch c := ext[1]; {
	case c == 'r':
		return n + 1
	case c >= 's' && c <= 'y':
		return 101 + int(c-'s')*100 + n
	case c == 'z':
		return n
	}
	return math.MaxInt
}

func (p *NZBParser) inspectFileByContent(ctx context.Context, file manifest.File) (contentResult, error) {
	result := contentResult{file: file, fileType: storage.NZBFileTypeUnknown}
	if len(file.Segments) == 0 {
		return result, fmt.Errorf("no segments in file %s", file.Filename)
	}

	// Prefer the first/header-shaped articles, but keep searching when an
	// early part is definitively missing. Only one healthy article body is
	// needed for yEnc filename and magic-byte detection.
	data, err := fetchFileHeaderPrefix(ctx, p.source, file, defaultMaxSnippetSize)
	if err != nil {
		return result, fmt.Errorf("failed to fetch segment header for file %s: %w", file.Filename, err)
	}
	if data == nil {
		return result, fmt.Errorf("segment header for file %s contained no yEnc metadata", file.Filename)
	}
	result.actualFilename = data.Name
	result.articleObserved = true
	result.fileSize = data.Size
	result.segmentSize = decodedPartSize(data)
	result.partNumber = data.Part
	result.partBegin = data.Begin

	if data.Name != "" {
		fileType := p.detectFileType(data.Name)
		if fileType != storage.NZBFileTypeUnknown {
			result.fileType = fileType
			return result, nil
		}
	}

	fileType, inferredExtension := p.detectFileTypeAndExtensionFromContent(data.Snippet)
	result.fileType = fileType
	if result.fileType == storage.NZBFileTypeMedia && inferredExtension != "" &&
		p.detectFileType(result.actualFilename) == storage.NZBFileTypeUnknown {
		if result.actualFilename == "" {
			result.actualFilename = file.Filename
		}
		result.actualFilename += inferredExtension
	}
	return result, nil
}

func decodedPartSize(data *nntp.YencMetadata) int64 {
	if data == nil {
		return 0
	}
	if data.PartSize > 0 {
		return data.PartSize
	}
	// Begin/End are one-based yEnc positions. An all-zero pair means the
	// metadata did not provide a range; treating it as one byte poisons every
	// subsequent segment offset.
	if data.Begin > 0 && data.End >= data.Begin {
		return data.End - data.Begin + 1
	}
	return 0
}

// detectFileTypeAndExtensionFromContent classifies an extensionless post from
// its leading bytes and returns a canonical extension when the signature is
// specific enough to build a streamable filename.
func (p *NZBParser) detectFileTypeAndExtensionFromContent(data []byte) (storage.NZBFileType, string) {
	switch {
	case len(data) == 0:
		return storage.NZBFileTypeUnknown, ""
	// Parity data is not playable content, including when the filename is
	// obfuscated, so never surface it as a streamable file.
	case bytes.HasPrefix(data, []byte("PAR2\x00PKT")):
		return storage.NZBFileTypeIgnore, ""
	case bytes.HasPrefix(data, []byte("Rar!\x1A\x07\x00")), bytes.HasPrefix(data, []byte("Rar!\x1A\x07\x01\x00")):
		return storage.NZBFileTypeRar, ""
	// A split ZIP starts with the spanning marker before its first header.
	case bytes.HasPrefix(data, []byte("PK\x03\x04")), bytes.HasPrefix(data, []byte("PK\x07\x08")):
		return storage.NZBFileTypeZip, ""
	case bytes.HasPrefix(data, []byte{0x37, 0x7A, 0xBC, 0xAF, 0x27, 0x1C}):
		return storage.NZBFileTypeSevenZip, ""
	case bytes.HasPrefix(data, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		return storage.NZBFileTypeMedia, ".mkv"
	case len(data) >= 8 && bytes.Equal(data[4:8], []byte("ftyp")):
		return storage.NZBFileTypeMedia, ".mp4"
	case len(data) >= 12 && bytes.HasPrefix(data, []byte("RIFF")) && bytes.Equal(data[8:12], []byte("AVI ")):
		return storage.NZBFileTypeMedia, ".avi"
	// MPEG-1/2 program and video streams.
	case bytes.HasPrefix(data, []byte{0x00, 0x00, 0x01, 0xBA}), bytes.HasPrefix(data, []byte{0x00, 0x00, 0x01, 0xB3}):
		return storage.NZBFileTypeMedia, ".mpg"
	// TS packets are 188 bytes, so the next sync byte sits at index 188.
	case len(data) > 188 && data[0] == 0x47 && data[188] == 0x47:
		return storage.NZBFileTypeMedia, ".ts"
	}
	return storage.NZBFileTypeUnknown, ""
}
