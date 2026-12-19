package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/sirrobot01/decypharr/internal/customerror"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

// The head check sees only the first bytes, which are right both when a
// file's later pieces are served in the wrong order and when unrelated posted
// data is joined onto its end. The layout check reads the places the
// container's own structure points to: the declared end of the file, the
// index, and a few positions the index names. Each read costs about one
// article.

const (
	layoutHeadBytes   = 64 << 10
	layoutProbeBytes  = 4 << 10
	layoutCuesBytes   = 256 << 10
	layoutMaxMP4Boxes = 32
	// layoutSizeSlack is how far a file's end may sit from the end its
	// container declares. Some muxers leave a few bytes of slack either way;
	// the faults this check exists for move the end by whole posted files.
	layoutSizeSlack = 64 << 10
)

// layoutClusterHits is how many index-named cluster positions are checked.
var layoutClusterHits = 4

// layoutReadFunc reads up to n bytes at off.
type layoutReadFunc func(ctx context.Context, off int64, n int) ([]byte, error)

func errLayout(format string, args ...any) error {
	return fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), customerror.UsenetCorruptContentError)
}

// checkContainerLayout checks a media file's structure against its served
// size. It returns nil when the container is not one it can check, or when
// the structure does not settle the question (an unknown-size stream, a
// fragmented MP4).
func checkContainerLayout(ctx context.Context, size int64, read layoutReadFunc) error {
	if size <= 0 {
		return nil
	}
	head, err := read(ctx, 0, int(min(int64(layoutHeadBytes), size)))
	if err != nil {
		return err
	}
	switch {
	case bytes.HasPrefix(head, []byte{0x1A, 0x45, 0xDF, 0xA3}):
		err = checkMatroskaLayout(ctx, size, head, read)
	case len(head) >= 8 && isMP4BoxType(head[4:8]):
		err = checkMP4Layout(ctx, size, read)
	}
	if err != nil {
		return err
	}
	// The end of the file must be served whatever the container.
	tail := min(int64(layoutProbeBytes), size)
	_, err = read(ctx, size-tail, int(tail))
	return err
}

// ebmlID reads an EBML element ID (marker bits kept).
func ebmlID(b []byte) (uint32, int, bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false
	}
	n := 1
	for mask := byte(0x80); b[0]&mask == 0; mask >>= 1 {
		n++
	}
	if n > 4 || len(b) < n {
		return 0, 0, false
	}
	var id uint32
	for i := range n {
		id = id<<8 | uint32(b[i])
	}
	return id, n, true
}

// ebmlSize reads an EBML data size; unknown reports the reserved all-ones
// value used for streams of unknown length.
func ebmlSize(b []byte) (size int64, n int, unknown, ok bool) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, false, false
	}
	n = 1
	mask := byte(0x80)
	for b[0]&mask == 0 {
		n++
		mask >>= 1
	}
	if n > 8 || len(b) < n {
		return 0, 0, false, false
	}
	v := uint64(b[0] & (mask - 1))
	allOnes := v == uint64(mask-1)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
		allOnes = allOnes && b[i] == 0xFF
	}
	if allOnes {
		return 0, n, true, true
	}
	if v > 1<<62 {
		return 0, 0, false, false
	}
	return int64(v), n, false, true
}

// ebmlElement is one element header inside a buffer.
type ebmlElement struct {
	id      uint32
	start   int   // offset of the ID in the buffer
	data    int   // offset of the data in the buffer
	size    int64 // data size; -1 when unknown
	headLen int
}

func readEBMLElement(b []byte, off int) (ebmlElement, bool) {
	if off < 0 || off >= len(b) {
		return ebmlElement{}, false
	}
	id, idLen, ok := ebmlID(b[off:])
	if !ok {
		return ebmlElement{}, false
	}
	size, sizeLen, unknown, ok := ebmlSize(b[off+idLen:])
	if !ok {
		return ebmlElement{}, false
	}
	if unknown {
		size = -1
	}
	return ebmlElement{id: id, start: off, data: off + idLen + sizeLen, size: size, headLen: idLen + sizeLen}, true
}

func ebmlUint(b []byte) int64 {
	var v int64
	for _, c := range b {
		v = v<<8 | int64(c)
	}
	return v
}

const (
	mkvEBML       = 0x1A45DFA3
	mkvSegment    = 0x18538067
	mkvSeekHead   = 0x114D9B74
	mkvSeek       = 0x4DBB
	mkvSeekID     = 0x53AB
	mkvSeekPos    = 0x53AC
	mkvCues       = 0x1C53BB6B
	mkvCuePoint   = 0xBB
	mkvCueTrkPos  = 0xB7
	mkvCueCluster = 0xF1
	mkvCluster    = 0x1F43B675
)

func checkMatroskaLayout(ctx context.Context, size int64, head []byte, read layoutReadFunc) error {
	ebml, ok := readEBMLElement(head, 0)
	if !ok || ebml.id != mkvEBML || ebml.size < 0 {
		return errLayout("unreadable Matroska EBML header")
	}
	seg, ok := readEBMLElement(head, ebml.data+int(ebml.size))
	if !ok || seg.id != mkvSegment {
		return nil // not a layout this check understands
	}
	segData := int64(seg.data)
	if seg.size >= 0 {
		end := segData + seg.size
		if end > size+layoutSizeSlack || size > end+layoutSizeSlack {
			return errLayout("file is %d bytes but its Matroska segment ends at byte %d", size, end)
		}
	}

	// Find the Cues position in the SeekHead near the start of the segment.
	cuesPos := int64(-1)
	for off := seg.data; off < len(head); {
		el, ok := readEBMLElement(head, off)
		if !ok || el.size < 0 || el.id == mkvCluster {
			break
		}
		if el.id == mkvSeekHead {
			end := min(el.data+int(el.size), len(head))
			for s := el.data; s < end; {
				seek, ok := readEBMLElement(head, s)
				if !ok || seek.size < 0 {
					break
				}
				if seek.id == mkvSeek {
					var id []byte
					pos := int64(-1)
					sEnd := min(seek.data+int(seek.size), end)
					for c := seek.data; c < sEnd; {
						child, ok := readEBMLElement(head, c)
						if !ok || child.size < 0 || child.data+int(child.size) > sEnd {
							break
						}
						body := head[child.data : child.data+int(child.size)]
						switch child.id {
						case mkvSeekID:
							id = body
						case mkvSeekPos:
							pos = ebmlUint(body)
						}
						c = child.data + int(child.size)
					}
					if pos >= 0 && bytes.Equal(id, []byte{0x1C, 0x53, 0xBB, 0x6B}) {
						cuesPos = pos
					}
				}
				s = seek.data + int(seek.size)
			}
			break
		}
		off = el.data + int(el.size)
	}
	if cuesPos < 0 {
		return nil
	}

	cuesAt := segData + cuesPos
	if cuesAt+4 > size {
		if cuesAt <= size+layoutSizeSlack {
			return nil // a slightly short file can lose its index
		}
		return errLayout("Matroska index at byte %d lies past the end of the %d-byte file", cuesAt, size)
	}
	cues, err := read(ctx, cuesAt, int(min(int64(layoutCuesBytes), size-cuesAt)))
	if err != nil {
		return err
	}
	el, ok := readEBMLElement(cues, 0)
	if !ok || el.id != mkvCues {
		return errLayout("no Matroska index at byte %d, where the file's own SeekHead points", cuesAt)
	}

	// Collect cluster positions named by the index and check a spread of them.
	var clusters []int64
	end := len(cues)
	if el.size >= 0 {
		end = min(end, el.data+int(el.size))
	}
	for off := el.data; off < end; {
		cp, ok := readEBMLElement(cues, off)
		if !ok || cp.size < 0 || cp.data+int(cp.size) > end {
			break
		}
		if cp.id == mkvCuePoint {
			for c := cp.data; c < cp.data+int(cp.size); {
				child, ok := readEBMLElement(cues, c)
				if !ok || child.size < 0 || child.data+int(child.size) > cp.data+int(cp.size) {
					break
				}
				if child.id == mkvCueTrkPos {
					for g := child.data; g < child.data+int(child.size); {
						gc, ok := readEBMLElement(cues, g)
						if !ok || gc.size < 0 || gc.data+int(gc.size) > child.data+int(child.size) {
							break
						}
						if gc.id == mkvCueCluster {
							clusters = append(clusters, ebmlUint(cues[gc.data:gc.data+int(gc.size)]))
						}
						g = gc.data + int(gc.size)
					}
				}
				c = child.data + int(child.size)
			}
		}
		off = cp.data + int(cp.size)
	}
	if len(clusters) == 0 {
		return nil
	}
	picks := []int{0}
	for i := 1; i < layoutClusterHits; i++ {
		picks = append(picks, i*(len(clusters)-1)/(layoutClusterHits-1))
	}
	checked := map[int64]bool{}
	for _, i := range picks {
		pos := segData + clusters[i]
		if checked[pos] {
			continue
		}
		checked[pos] = true
		if pos+4 > size {
			if pos <= size+layoutSizeSlack {
				continue
			}
			return errLayout("Matroska cluster at byte %d lies past the end of the %d-byte file", pos, size)
		}
		b, err := read(ctx, pos, 4)
		if err != nil {
			return err
		}
		if id, _, ok := ebmlID(b); !ok || id != mkvCluster {
			return errLayout("no Matroska cluster at byte %d, where the file's own index points", pos)
		}
	}
	return nil
}

func isMP4BoxType(t []byte) bool {
	switch string(t) {
	case "ftyp", "styp", "moov", "mdat", "free", "skip", "wide", "pnot":
		return true
	}
	return false
}

func printableBoxType(t []byte) bool {
	for _, c := range t {
		if c < 0x20 || c > 0x7E {
			if c != 0xA9 { // '©'
				return false
			}
		}
	}
	return true
}

// checkMP4Layout walks the top-level boxes, which must end exactly at the end
// of the file. Fragmented files with many boxes are left unchecked.
func checkMP4Layout(ctx context.Context, size int64, read layoutReadFunc) error {
	var off int64
	for range layoutMaxMP4Boxes {
		if off == size {
			return nil
		}
		if off+8 > size {
			return errLayout("MP4 box at byte %d runs past the end of the %d-byte file", off, size)
		}
		b, err := read(ctx, off, 16)
		if err != nil {
			return err
		}
		if len(b) < 8 {
			return errLayout("short MP4 box header at byte %d", off)
		}
		boxSize := int64(binary.BigEndian.Uint32(b[0:4]))
		if !printableBoxType(b[4:8]) {
			return errLayout("no MP4 box at byte %d, where the previous box ends", off)
		}
		switch boxSize {
		case 0:
			return nil // runs to the end of the file
		case 1:
			if len(b) < 16 {
				return errLayout("short MP4 large-box header at byte %d", off)
			}
			boxSize = int64(binary.BigEndian.Uint64(b[8:16]))
		}
		if boxSize < 8 || boxSize > size-off {
			return errLayout("MP4 box at byte %d claims %d bytes; the file has %d after it", off, boxSize, size-off)
		}
		off += boxSize
	}
	return nil
}

// VerifyFileLayout reads where a media file's container structure points and
// fails when the served bytes disagree with it. See checkContainerLayout.
func (u *Usenet) VerifyFileLayout(ctx context.Context, file *storage.NZBFile) error {
	if file.Size <= 0 {
		return nil
	}
	entry, err := u.createEntry(file, 0, RetentionWindow)
	if err != nil {
		return err
	}
	defer entry.cleanup()

	readerAt, _, err := entry.getOrCreateReader()
	if err != nil {
		return err
	}
	cursor := readerAt.OpenCursor()
	defer cursor.Close()

	read := func(ctx context.Context, off int64, n int) ([]byte, error) {
		buf := make([]byte, n)
		got, err := cursor.ReadAtContext(ctx, buf, off)
		if got == n || (err == nil && got > 0) || (errors.Is(err, io.EOF) && got > 0) {
			return buf[:got], nil
		}
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		if nntp.IsArticleNotFoundError(err) {
			return nil, fmt.Errorf("article at byte %d of %q missing: %w", off, file.Name, customerror.UsenetSegmentMissingError)
		}
		return nil, err
	}
	if err := checkContainerLayout(ctx, file.Size, read); err != nil {
		return fmt.Errorf("%q: %w", file.Name, err)
	}
	return nil
}
