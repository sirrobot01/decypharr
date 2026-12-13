package parser

import (
	"io"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/storage"
)

func TestArticleReaderAtReadsAcrossSlicedSegments(t *testing.T) {
	t.Parallel()

	backend := &fakeArticleBackend{bodySize: 8}
	broker := newArticleBroker(backend, 2, 1<<20)
	layout, err := newSegmentLayout([]storage.NZBSegment{
		{MessageID: "abcdefgh", Bytes: 6, SegmentDataStart: 1},
		{MessageID: "ijklmnop", Bytes: 4, SegmentDataStart: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := &articleReaderAt{ctx: t.Context(), source: broker, layout: layout}
	buffer := make([]byte, 6)
	if _, err := reader.ReadAt(buffer, 4); err != nil {
		t.Fatal(err)
	}
	if got, want := string(buffer), "fgklmn"; got != want {
		t.Fatalf("cross-segment read = %q, want %q", got, want)
	}
	if got := backend.fetches.Load(); got != 2 {
		t.Fatalf("network fetches = %d, want 2", got)
	}
	if _, err := reader.ReadAt(buffer[:2], 4); err != nil {
		t.Fatal(err)
	}
	if got := backend.fetches.Load(); got != 2 {
		t.Fatalf("cached read network fetches = %d, want 2", got)
	}
	if n, err := reader.ReadAt(make([]byte, 2), 9); n != 1 || err != io.EOF {
		t.Fatalf("tail read = (%d, %v), want (1, EOF)", n, err)
	}
}
