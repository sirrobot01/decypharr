package parser

import (
	"context"
	"fmt"
	"io"
	"sort"

	"golang.org/x/sync/errgroup"
)

// articleReaderAt is a zero-prefetch random-access view over a segment
// layout. Every body read goes through ArticleSource, so archive listing
// shares the same deduplication, cache, and concurrency budget as
// classification.
type articleReaderAt struct {
	ctx    context.Context
	source ArticleSource
	layout *segmentLayout
	// workers caps the concurrent article loads of one read; it matches the
	// job's broker slots.
	workers int
}

// ReadAt loads the articles under p concurrently.
func (r *articleReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative archive read offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.layout.size {
		return 0, io.EOF
	}
	end := min(off+int64(len(p)), r.layout.size)
	ends := r.layout.ends
	first := sort.Search(len(ends), func(i int) bool { return ends[i] > off })
	last := sort.Search(len(ends), func(i int) bool { return ends[i] >= end })

	bodies := make([][]byte, last-first+1)
	g, ctx := errgroup.WithContext(r.ctx)
	g.SetLimit(max(r.workers, 1))
	for i := range bodies {
		g.Go(func() (err error) {
			bodies[i], err = fetchSegmentData(ctx, r.source, r.layout.segments[first+i])
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}

	read := 0
	for i, data := range bodies {
		segment := r.layout.segments[first+i]
		if int64(len(data)) != segment.Bytes {
			return read, fmt.Errorf("archive segment %s has %d of %d decoded bytes", segment.MessageID, len(data), segment.Bytes)
		}
		within := off + int64(read) - (ends[first+i] - segment.Bytes)
		read += copy(p[read:], data[within:])
	}
	if read != len(p) {
		return read, io.EOF
	}
	return read, nil
}
