package parser

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
	"github.com/sourcegraph/conc/iter"
)

// claimArchiveVolumes completes split 7z and ZIP sets whose volumes were
// posted under random names. Only the first volume of a set carries a
// signature, so the others stay unclassified. They are taken from the
// unclassified posts that follow the set's first volume in upload order,
// filling the places that named volumes leave open, as long as the archive
// confirms them: the 7z start header gives the size of the whole set, and the
// ZIP end record gives the number of the last volume.
func (p *NZBParser) claimArchiveVolumes(ctx context.Context, groups map[string]*FileGroup, results []contentResult) {
	var spare []contentResult
	for _, r := range results {
		if r.fileType == storage.NZBFileTypeUnknown && r.fileSize > 0 {
			spare = append(spare, r)
		}
	}
	slices.SortFunc(spare, func(a, b contentResult) int { return cmp.Compare(a.file.Number, b.file.Number) })

	for _, name := range slices.Sorted(maps.Keys(groups)) {
		g := groups[name]
		if len(spare) == 0 {
			return
		}
		if g.Type != storage.NZBFileTypeSevenZip && g.Type != storage.NZBFileTypeZip {
			continue
		}
		members := slices.SortedFunc(slices.Values(g.Files), func(a, b manifest.File) int { return cmp.Compare(a.Number, b.Number) })
		first := members[0]
		// Only an unclassified post among the members or right after them can
		// be a missing volume.
		s := sort.Search(len(spare), func(i int) bool { return spare[i].file.Number > first.Number })
		if s == len(spare) || spare[s].file.Number > members[len(members)-1].Number+1 {
			continue
		}
		head, err := fetchFileHeaderPrefix(ctx, p.source, first, 32)
		if err != nil || head.Begin > 1 {
			continue
		}
		var total int64
		switch h := head.Snippet; {
		case g.Type == storage.NZBFileTypeSevenZip && len(h) >= 32 && crc32.ChecksumIEEE(h[12:]) == binary.LittleEndian.Uint32(h[8:]):
			total = int64(32 + binary.LittleEndian.Uint64(h[12:]) + binary.LittleEndian.Uint64(h[20:]))
		case g.Type == storage.NZBFileTypeZip && bytes.HasPrefix(h, []byte("PK\x07\x08")):
		default:
			continue
		}

		mapper := iter.Mapper[manifest.File, *nntp.YencMetadata]{MaxGoroutines: p.maxConcurrent}
		metas := mapper.Map(members[1:], func(f *manifest.File) *nntp.YencMetadata {
			if g.fileMeta[fileMetaKey(*f)].fileSize > 0 {
				return nil
			}
			data, _ := fetchFileHeaderPrefix(ctx, p.source, *f, metadataOnly)
			return data
		})
		for i, data := range metas {
			p.recordFileMetadata(g, members[i+1], data)
		}

		// Walk the posts in upload order; spareAt[i] is the index in spare of
		// posts[i], or -1 for a member of the group.
		posts := []manifest.File{first}
		sizes := []int64{head.Size}
		spareAt := []int{-1}
		acc := head.Size
		m := 1
		done := acc == total
	walk:
		for !done {
			var post manifest.File
			var size int64
			switch {
			case m < len(members) && (s == len(spare) || members[m].Number < spare[s].file.Number):
				post = members[m]
				m++
				// A named volume must sit at its own place.
				if o := volumeOrder(post.Filename); o < math.MaxInt-1 && o != len(posts)+1 {
					break walk
				}
				if size = g.fileMeta[fileMetaKey(post)].fileSize; size <= 0 {
					break walk
				}
				spareAt = append(spareAt, -1)
			case s < len(spare):
				post, size = spare[s].file, spare[s].fileSize
				spareAt = append(spareAt, s)
				s++
			default:
				break walk
			}
			posts, sizes = append(posts, post), append(sizes, size)
			acc += size

			if g.Type == storage.NZBFileTypeSevenZip {
				if acc > total {
					break
				}
				done = acc == total
				continue
			}
			// Split ZIP volumes share one size but for the last, which holds
			// the end record: its disk number is the last volume's, and the
			// central directory starts inside a volume of the set.
			if size >= sizes[0] {
				if size > sizes[0] {
					break
				}
				continue
			}
			last := slices.MaxFunc(post.Segments, func(a, b manifest.Segment) int { return cmp.Compare(a.Number, b.Number) })
			body, err := p.source.Body(ctx, last.MessageID)
			if err != nil {
				break
			}
			i := bytes.LastIndex(body, []byte("PK\x05\x06"))
			if i < 0 || len(body)-i < 22 {
				break
			}
			disk, cdDisk := int(binary.LittleEndian.Uint16(body[i+4:])), int(binary.LittleEndian.Uint16(body[i+6:]))
			done = disk == len(posts)-1 && cdDisk <= disk && int64(binary.LittleEndian.Uint32(body[i+16:])) < sizes[cdDisk]
			if !done {
				break
			}
		}
		if !done || m != len(members) || !slices.ContainsFunc(spareAt, func(j int) bool { return j >= 0 }) {
			continue
		}

		g.Files = g.Files[:0]
		var claimed []int
		for i, post := range posts {
			switch {
			case g.Type == storage.NZBFileTypeSevenZip:
				post.Filename = fmt.Sprintf("%s.7z.%03d", g.BaseName, i+1)
			case i == len(posts)-1:
				post.Filename = g.BaseName + ".zip"
			default:
				post.Filename = fmt.Sprintf("%s.z%02d", g.BaseName, i+1)
			}
			if j := spareAt[i]; j >= 0 {
				r := spare[j]
				r.file, r.actualFilename = post, post.Filename
				g.add(r)
				claimed = append(claimed, j)
				continue
			}
			g.Files = append(g.Files, post)
		}
		p.logger.Info().Str("group", g.BaseName).Int("claimed", len(claimed)).Msg("Claimed obfuscated archive volumes")
		for i, j := range claimed {
			spare = slices.Delete(spare, j-i, j-i+1)
		}
	}
}

// mergeObfuscatedRarGroups detects and merges RAR FileGroups that likely belong
// to the same multi-volume archive but couldn't be grouped due to obfuscated
// subjects/filenames.
//
// Obfuscation detection: When an NZB has random subjects (e.g., "yXIBWWn7qKVUVpS6")
// instead of descriptive filenames (e.g., "movie.part01.rar"), each RAR volume
// ends up in its own single-file group. This function merges those back together.
func (p *NZBParser) mergeObfuscatedRarGroups(groups map[string]*FileGroup) map[string]*FileGroup {
	var singleFileRarGroups []*FileGroup
	var otherGroups []*FileGroup

	for _, group := range groups {
		if group.Type == storage.NZBFileTypeRar && len(group.Files) == 1 {
			singleFileRarGroups = append(singleFileRarGroups, group)
		} else {
			otherGroups = append(otherGroups, group)
		}
	}
	if len(singleFileRarGroups) <= 1 || p.hasDeterminableDistinctRARGroups(singleFileRarGroups) {
		return groups
	}
	sortFileGroups(singleFileRarGroups)
	p.logger.Debug().
		Int("single_file_rar_groups", len(singleFileRarGroups)).
		Msg("Detected potential obfuscated RAR archive, merging groups")

	mergedGroup := &FileGroup{
		BaseName:       singleFileRarGroups[0].BaseName,
		ActualFilename: singleFileRarGroups[0].ActualFilename,
		Type:           storage.NZBFileTypeRar,
		Files:          make([]manifest.File, 0, len(singleFileRarGroups)),
		fileMeta:       make(map[string]filePartMeta),
		Groups:         make(map[string]struct{}),
	}
	for _, group := range singleFileRarGroups {
		mergedGroup.articleObserved = mergedGroup.articleObserved || group.articleObserved
		mergedGroup.Files = append(mergedGroup.Files, group.Files...)
		for key, meta := range group.fileMeta {
			mergedGroup.fileMeta[key] = meta
		}
		for g := range group.Groups {
			mergedGroup.Groups[g] = struct{}{}
		}
	}
	// Upload order typically matches volume order for obfuscated volumes.
	sort.Slice(mergedGroup.Files, func(i, j int) bool {
		return mergedGroup.Files[i].Number < mergedGroup.Files[j].Number
	})

	result := make(map[string]*FileGroup)
	result[mergedGroup.BaseName] = mergedGroup
	for _, group := range otherGroups {
		key := group.BaseName
		if _, taken := result[key]; taken {
			key = typedGroupKey(group.BaseName, group.Type)
		}
		result[key] = group
	}

	p.logger.Info().
		Int("merged_files", len(mergedGroup.Files)).
		Str("group_name", mergedGroup.BaseName).
		Msg("Merged obfuscated RAR groups into single group")

	return result
}

// hasDeterminableDistinctRARGroups prevents the obfuscation fallback from
// combining clearly named standalone archives. Truly obfuscated names remain
// mergeable because their family cannot be determined from the NZB/yEnc name.
func (p *NZBParser) hasDeterminableDistinctRARGroups(groups []*FileGroup) bool {
	families := make(map[string]struct{})
	reliable := 0
	for _, group := range groups {
		// Only a posted name that itself says RAR names a family. A volume
		// typed by its content was posted under an opaque name, whatever its
		// length or shape.
		name := group.Files[0].Filename
		if p.detectFileType(name) != storage.NZBFileTypeRar {
			continue
		}
		family := p.getBaseFilename(name)
		if family == "" || likelyObfuscatedBase(family) {
			continue
		}
		reliable++
		families[strings.ToLower(family)] = struct{}{}
	}
	// More than one readable family is definitely unrelated. A mixture of a
	// readable archive and opaque names is also insufficient evidence to join.
	return len(families) > 1 || (reliable > 0 && reliable < len(groups))
}

func likelyObfuscatedBase(name string) bool {
	name = strings.Trim(name, `" -`)
	if len(name) < 12 || strings.ContainsAny(name, " ._[](){}") {
		return false
	}
	letters, digits, upper, lower := 0, 0, 0, 0
	for _, r := range name {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r >= 'A' && r <= 'Z':
			letters++
			upper++
		case r >= 'a' && r <= 'z':
			letters++
			lower++
		default:
			return false
		}
	}
	return letters+digits == len(name) && (digits > 0 || (upper > 0 && lower > 0))
}
