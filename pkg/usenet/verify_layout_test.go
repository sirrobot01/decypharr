package usenet

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/sirrobot01/decypharr/internal/customerror"
)

// mkvElement encodes an element with an 8-byte size field.
func mkvElement(id []byte, body []byte) []byte {
	out := append([]byte{}, id...)
	size := make([]byte, 8)
	binary.BigEndian.PutUint64(size, uint64(len(body)))
	size[0] = 0x01
	out = append(out, size...)
	return append(out, body...)
}

func mkvUint(v uint64) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, v)
	return b
}

// buildMKV returns a Matroska file whose SeekHead points to Cues at the end,
// with cue points for each of its clusters.
func buildMKV(clusters int, clusterBytes int) []byte {
	ebml := mkvElement([]byte{0x1A, 0x45, 0xDF, 0xA3}, mkvElement([]byte{0x42, 0x82}, []byte("matroska")))

	seekHeadLen := len(mkvElement([]byte{0x11, 0x4D, 0x9B, 0x74},
		mkvElement([]byte{0x4D, 0xBB}, append(
			mkvElement([]byte{0x53, 0xAB}, []byte{0x1C, 0x53, 0xBB, 0x6B}),
			mkvElement([]byte{0x53, 0xAC}, mkvUint(0))...))))

	var body bytes.Buffer
	var positions []uint64
	pos := uint64(seekHeadLen)
	for i := range clusters {
		payload := bytes.Repeat([]byte{byte(i + 1)}, clusterBytes)
		c := mkvElement([]byte{0x1F, 0x43, 0xB6, 0x75}, payload)
		positions = append(positions, pos)
		pos += uint64(len(c))
		body.Write(c)
	}
	var cues bytes.Buffer
	for i, p := range positions {
		cues.Write(mkvElement([]byte{0xBB}, append(
			mkvElement([]byte{0xB3}, mkvUint(uint64(i))),
			mkvElement([]byte{0xB7}, append(
				mkvElement([]byte{0xF7}, []byte{1}),
				mkvElement([]byte{0xF1}, mkvUint(p))...))...)))
	}
	cuesPos := pos
	seekHead := mkvElement([]byte{0x11, 0x4D, 0x9B, 0x74},
		mkvElement([]byte{0x4D, 0xBB}, append(
			mkvElement([]byte{0x53, 0xAB}, []byte{0x1C, 0x53, 0xBB, 0x6B}),
			mkvElement([]byte{0x53, 0xAC}, mkvUint(cuesPos))...)))

	segment := append(append(seekHead, body.Bytes()...), mkvElement([]byte{0x1C, 0x53, 0xBB, 0x6B}, cues.Bytes())...)
	return append(ebml, mkvElement([]byte{0x18, 0x53, 0x80, 0x67}, segment)...)
}

func readerOver(data []byte) layoutReadFunc {
	return func(_ context.Context, off int64, n int) ([]byte, error) {
		if off < 0 || off >= int64(len(data)) {
			return nil, io.EOF
		}
		end := min(int64(len(data)), off+int64(n))
		return data[off:end], nil
	}
}

func layoutErr(data []byte) error {
	return checkContainerLayout(context.Background(), int64(len(data)), readerOver(data))
}

func wantCorrupt(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, customerror.UsenetCorruptContentError) {
		t.Fatalf("err = %v, want corrupt content", err)
	}
}

func TestMatroskaLayoutAcceptsIntactFile(t *testing.T) {
	if err := layoutErr(buildMKV(12, 3000)); err != nil {
		t.Fatal(err)
	}
}

// Unrelated posted data joined onto the end of a video.
func TestMatroskaLayoutRejectsAppendedData(t *testing.T) {
	mkv := buildMKV(12, 3000)
	joined := append(append([]byte{}, mkv...), bytes.Repeat([]byte("Rar!"), 40000)...)
	wantCorrupt(t, layoutErr(joined))
}

// A 6-volume set's short last volume served before the fifth: same size,
// same head, bytes in the wrong place.
func TestMatroskaLayoutRejectsSwappedVolumes(t *testing.T) {
	mkv := buildMKV(12, 3000)
	vol := len(mkv)/6 + 1
	cut4, cut5 := 4*vol, 5*vol
	swapped := append(append(append([]byte{}, mkv[:cut4]...), mkv[cut5:]...), mkv[cut4:cut5]...)
	if len(swapped) != len(mkv) || !bytes.Equal(swapped[:64], mkv[:64]) {
		t.Fatal("bad fixture")
	}
	wantCorrupt(t, layoutErr(swapped))
}

func TestMatroskaLayoutRejectsTruncatedFile(t *testing.T) {
	mkv := buildMKV(40, 9000)
	wantCorrupt(t, layoutErr(mkv[:len(mkv)-100000]))
}

func mp4Box(typ string, body []byte) []byte {
	out := make([]byte, 8)
	binary.BigEndian.PutUint32(out, uint32(8+len(body)))
	copy(out[4:], typ)
	return append(out, body...)
}

func TestMP4Layout(t *testing.T) {
	mp4 := slices3(mp4Box("ftyp", []byte("isom\x00\x00\x02\x00")), mp4Box("moov", make([]byte, 500)), mp4Box("mdat", make([]byte, 20000)))
	if err := layoutErr(mp4); err != nil {
		t.Fatal(err)
	}
	wantCorrupt(t, layoutErr(append(append([]byte{}, mp4...), make([]byte, 3000)...)))
}

func slices3(a, b, c []byte) []byte {
	return append(append(append([]byte{}, a...), b...), c...)
}

func TestLayoutIgnoresOtherContainers(t *testing.T) {
	avi := append([]byte("RIFF\x00\x00\x00\x00AVI LIST"), make([]byte, 10000)...)
	if err := layoutErr(avi); err != nil {
		t.Fatal(err)
	}
}

// A few bytes of slack at the end, as some muxers leave, pass.
func TestMatroskaLayoutAllowsSmallSlack(t *testing.T) {
	mkv := buildMKV(12, 3000)
	if err := layoutErr(append(append([]byte{}, mkv...), 0, 0, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if err := layoutErr(mkv[:len(mkv)-100]); err != nil {
		t.Fatal(err)
	}
}
