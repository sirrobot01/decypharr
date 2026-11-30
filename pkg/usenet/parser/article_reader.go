package parser

import (
	"context"
	"fmt"
	"io"
	"sort"
)

// articleReaderAt is a zero-prefetch random-access view over a segment
// layout. Every body read goes through ArticleSource, so archive listing
// shares the same deduplication, cache, and concurrency budget as
// classification.
type articleReaderAt struct {
	ctx    context.Context
	source ArticleSource
	layout *segmentLayout
}

func (r *articleReaderAt) ReadAt(buffer []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, fmt.Errorf("negative archive read offset %d", offset)
	}
	if len(buffer) == 0 {
		return 0, nil
	}
	if offset >= r.layout.size {
		return 0, io.EOF
	}

	ends := r.layout.ends
	index := sort.Search(len(ends), func(i int) bool { return ends[i] > offset })
	read := 0
	position := offset
	for read < len(buffer) && index < len(ends) {
		if err := r.ctx.Err(); err != nil {
			return read, err
		}
		segment := r.layout.segments[index]
		data, err := fetchSegmentData(r.ctx, r.source, segment)
		if err != nil {
			return read, err
		}
		within := position - (ends[index] - segment.Bytes)
		if within >= int64(len(data)) {
			return read, fmt.Errorf("archive segment %s offset %d exceeds %d decoded bytes", segment.MessageID, within, len(data))
		}
		n := copy(buffer[read:], data[within:])
		read += n
		position += int64(n)
		if position == ends[index] {
			index++
		}
	}
	if read != len(buffer) {
		return read, io.EOF
	}
	return read, nil
}
