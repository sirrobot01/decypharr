package parser

import (
	"cmp"
	"fmt"
	"slices"
	"sort"

	"github.com/sirrobot01/decypharr/pkg/storage"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

// segmentLayout is an immutable prefix index over decoded article segments.
// Archive listing reads through it and maps every entry range with a binary
// search instead of rescanning the entire NZB segment list.
type segmentLayout struct {
	segments []storage.NZBSegment
	ends     []int64 // exclusive absolute end for each segment
	size     int64
}

func newSegmentLayout(segments []storage.NZBSegment) (*segmentLayout, error) {
	layout := &segmentLayout{
		segments: segments,
		ends:     make([]int64, len(segments)),
	}
	for index, segment := range segments {
		if segment.MessageID == "" {
			return nil, fmt.Errorf("segment %d has no message ID", index)
		}
		if segment.Bytes <= 0 {
			return nil, fmt.Errorf("segment %s has non-positive size %d", segment.MessageID, segment.Bytes)
		}
		end := layout.size + segment.Bytes
		if end < layout.size {
			return nil, fmt.Errorf("segment layout size overflows int64 at segment %s", segment.MessageID)
		}
		layout.ends[index] = end
		layout.size = end
	}
	return layout, nil
}

// slice returns descriptors covering [offset, offset+length), with output
// offsets that start at out.
func (l *segmentLayout) slice(offset, length, out int64) ([]storage.NZBSegment, error) {
	if length <= 0 {
		return nil, nil
	}
	if offset < 0 {
		return nil, fmt.Errorf("negative offset: %d", offset)
	}
	end := offset + length
	if end < offset {
		return nil, fmt.Errorf("range overflows int64: offset=%d length=%d", offset, length)
	}
	if offset >= l.size || end > l.size {
		covered := max(int64(0), l.size-offset)
		covered = min(covered, length)
		return nil, fmt.Errorf("range [%d, %d] is only partially covered (%d of %d bytes)", offset, end-1, covered, length)
	}

	first := sort.Search(len(l.ends), func(index int) bool {
		return l.ends[index] > offset
	})
	last := sort.Search(len(l.ends), func(index int) bool {
		return l.ends[index] >= end
	})
	if first == len(l.ends) || last == len(l.ends) {
		return nil, fmt.Errorf("range [%d, %d] has no source segments", offset, end-1)
	}

	result := make([]storage.NZBSegment, 0, last-first+1)
	var outputPosition int64
	for index := first; index <= last; index++ {
		segment := l.segments[index]
		segmentStart := int64(0)
		if index > 0 {
			segmentStart = l.ends[index-1]
		}
		segmentEnd := l.ends[index]
		overlapStart := max(segmentStart, offset)
		overlapEnd := min(segmentEnd, end)
		bytesToRead := overlapEnd - overlapStart
		segment.SegmentDataStart += overlapStart - segmentStart
		segment.Bytes = bytesToRead
		segment.StartOffset = out + outputPosition
		segment.EndOffset = out + outputPosition + bytesToRead - 1
		result = append(result, segment)
		outputPosition += bytesToRead
	}
	if outputPosition != length {
		return nil, fmt.Errorf("range [%d, %d] has a source gap (%d of %d bytes covered)", offset, end-1, outputPosition, length)
	}
	return result, nil
}

// getNZBSegments maps one posted file's articles to decoded byte ranges and
// returns them with the file's decoded size.
func getNZBSegments(index int, file manifest.File, group *FileGroup) (int64, []storage.NZBSegment) {
	if len(file.Segments) == 0 {
		return 0, nil
	}

	slices.SortFunc(file.Segments, func(a, b manifest.Segment) int {
		return cmp.Compare(a.Number, b.Number)
	})

	// Segment numbers must form one contiguous range (usually 1..N, some
	// posters number from 0). A file with holes or duplicates cannot produce
	// a consistent offset map: the old code zero-filled missing slots, which
	// leaked segments with empty message-ids and offset 0 into the .meta
	// files, the streaming reader (non-monotonic offset table breaks its
	// binary search), and Download. Reject such files outright.
	minSegNum, maxSegNum := file.Segments[0].Number, file.Segments[0].Number
	for _, seg := range file.Segments {
		if seg.Number < minSegNum {
			minSegNum = seg.Number
		}
		if seg.Number > maxSegNum {
			maxSegNum = seg.Number
		}
	}
	if maxSegNum-minSegNum+1 != len(file.Segments) {
		return 0, nil
	}

	nzbSegments := make([]storage.NZBSegment, len(file.Segments))

	currentOffset := int64(0)
	metadata := *group.getMetadata()
	partMeta := group.fileMeta[fileMetaKey(file)]
	if partMeta.fileSize > 0 {
		metadata.fileSize = partMeta.fileSize
	}
	if partMeta.segmentSize > 0 {
		metadata.segmentSize = partMeta.segmentSize
	}

	fileSize := metadata.fileSize
	isLegacyPositionalLast := metadata.lastFileKey == "" && index == len(group.Files)-1
	isRecordedLast := metadata.lastFileKey != "" && metadata.lastFileKey == fileMetaKey(file)
	if partMeta.fileSize <= 0 && (isLegacyPositionalLast || isRecordedLast) {
		fileSize = metadata.lastFileSize
	}
	segmentGroup := ""
	if len(file.Groups) > 0 {
		segmentGroup = file.Groups[0]
	}

	for idx, segment := range file.Segments {
		// A segment without a message id can never be fetched; it would also
		// defeat the empty-slot duplicate check below.
		if segment.MessageID == "" {
			return 0, nil
		}
		segSize := metadata.segmentSize
		if segSize <= 0 {
			segSize = int64(float64(segment.Bytes) * 0.97)
		}
		if idx == len(file.Segments)-1 {
			// Last segment may be smaller
			// Last segment calculation
			// Check if the file size metadata assumes a different file (e.g. mixed groups)
			// Expected total size if all segments were full
			fullSegsSize := metadata.segmentSize * int64(len(file.Segments)-1) // size of all previous segments

			// If fileSize is inconsistent with the number of segments (too small or too large),
			// fallback to estimation for this last segment.
			// Threshold: if difference > 1.5 segments
			isSizeMismatch := false
			expectedTotal := fullSegsSize + metadata.segmentSize // rough estimate
			diff := fileSize - expectedTotal
			if diff < 0 {
				diff = -diff
			}
			if diff > (metadata.segmentSize*3)/2 {
				isSizeMismatch = true
			}

			if isSizeMismatch {
				// Fallback: estimate from encoded bytes
				segSize = int64(float64(segment.Bytes) * 0.97)
			} else {
				segSize = fileSize - fullSegsSize
			}
		}
		if segSize <= 0 {
			segSize = int64(float64(segment.Bytes) * 0.97)
		}
		if segSize <= 0 {
			return 0, nil
		}

		seg := storage.NZBSegment{
			Number:      segment.Number,
			MessageID:   segment.MessageID,
			Bytes:       segSize,
			StartOffset: currentOffset,
			EndOffset:   currentOffset + segSize - 1,
			Group:       segmentGroup,
		}

		// Normalize to the range base so 0- and 1-indexed numbering both map
		// onto a dense array. A duplicate number means the range check above
		// passed on count alone while another slot stays empty — reject.
		segIdx := segment.Number - minSegNum
		if nzbSegments[segIdx].MessageID != "" {
			return 0, nil
		}
		nzbSegments[segIdx] = seg
		currentOffset += segSize
	}
	return currentOffset, nzbSegments
}
