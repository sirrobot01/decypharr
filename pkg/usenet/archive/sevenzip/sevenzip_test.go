package sevenzip

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"unicode/utf16"

	javi "github.com/javi11/sevenzip"
	"github.com/ulikunitz/xz/lzma"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

func load(t testing.TB, pattern string) ([]byte, []archive.Volume) {
	t.Helper()
	names, err := filepath.Glob(pattern)
	if err != nil || len(names) == 0 {
		t.Fatalf("no volumes match %s: %v", pattern, err)
	}
	var data []byte
	var vols []archive.Volume
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, b...)
		vols = append(vols, archive.Volume{Name: filepath.Base(name), Size: int64(len(b))})
	}
	return data, vols
}

// solid builds a 7z archive with one stored folder of three files, which
// 7-Zip never writes. With a password the folder is Copy over 7zAES, and the
// third file does not start on an AES block boundary. With lzma2 the header
// is packed by LZMA2 behind an encoded header.
func solid(t testing.TB, password string, lzma2 bool) ([]byte, map[string][]byte) {
	t.Helper()
	rng := rand.New(rand.NewChaCha8([32]byte{1}))
	names := []string{"a.bin", "b.bin", "c.bin"}
	sizes := []int{4096, 1000, 777}
	files := map[string][]byte{}
	var plain []byte
	for i, name := range names {
		b := make([]byte, sizes[i])
		for j := range b {
			b[j] = byte(rng.Uint32())
		}
		files[name] = b
		plain = append(plain, b...)
	}

	num := func(h []byte, v int) []byte {
		switch {
		case v < 0x80:
			return append(h, byte(v))
		case v < 0x4000:
			return append(h, 0x80|byte(v>>8), byte(v))
		}
		return append(h, 0xc0|byte(v>>16), byte(v), byte(v>>8))
	}

	pack := plain
	folder := []byte{1, 1, methodCopy}
	unpackSizes := num(nil, len(plain))
	if password != "" {
		const cycles = 4
		iv := bytes.Repeat([]byte{7}, aes.BlockSize)
		props := append([]byte{0x40 | cycles, 0x0f}, iv...)
		pack = make([]byte, (len(plain)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
		copy(pack, plain)
		block, err := aes.NewCipher(crypto.SevenZipKey(password, nil, 1<<cycles))
		if err != nil {
			t.Fatal(err)
		}
		cipher.NewCBCEncrypter(block, iv).CryptBlocks(pack, pack)
		folder = []byte{2, 1, methodCopy, 0x24, 0x06, 0xf1, 0x07, 0x01, byte(len(props))}
		folder = append(folder, props...)
		folder = append(folder, 0, 1)
		unpackSizes = num(unpackSizes, len(plain))
	}

	h := []byte{idHeader, idMainStreamsInfo, idPackInfo, 0, 1, idSize}
	h = num(h, len(pack))
	h = append(h, idEnd, idUnpackInfo, idFolder, 1, 0)
	h = append(h, folder...)
	h = append(h, idCodersUnpackSize)
	h = append(h, unpackSizes...)
	h = append(h, idEnd, idSubStreamsInfo, idNumUnpackStream, 3, idSize)
	h = num(h, sizes[0])
	h = num(h, sizes[1])
	h = append(h, idEnd, idEnd, idFilesInfo, 3, idName)
	nameData := []byte{0}
	for _, name := range names {
		for _, c := range utf16.Encode([]rune(name)) {
			nameData = le.AppendUint16(nameData, c)
		}
		nameData = append(nameData, 0, 0)
	}
	h = num(h, len(nameData))
	h = append(h, nameData...)
	h = append(h, idEnd, idEnd)

	if lzma2 {
		var packed bytes.Buffer
		w, err := lzma.Writer2Config{DictCap: lzma.MinDictCap}.NewWriter2(&packed)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(h); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		enc := num([]byte{idEncodedHeader, idPackInfo}, len(pack))
		enc = num(append(enc, 1, idSize), packed.Len())
		// One LZMA2 coder whose property 0 selects a 4 KiB dictionary.
		enc = append(enc, idEnd, idUnpackInfo, idFolder, 1, 0, 1, 0x21, methodLZMA2, 1, 0, idCodersUnpackSize)
		enc = num(enc, len(h))
		enc = le.AppendUint32(append(enc, idCRC, 1), crc32.ChecksumIEEE(h))
		enc = append(enc, idEnd, idEnd)
		pack = append(pack, packed.Bytes()...)
		h = enc
	}

	start := append(slices.Clone(signature), make([]byte, 26)...)
	le.PutUint64(start[12:], uint64(len(pack)))
	le.PutUint64(start[20:], uint64(len(h)))
	le.PutUint32(start[28:], crc32.ChecksumIEEE(h))
	le.PutUint32(start[8:], crc32.ChecksumIEEE(start[12:]))
	return append(append(start, pack...), h...), files
}

// counter records which 64 KiB blocks, standing in for articles, are read.
type counter struct {
	r      io.ReaderAt
	blocks map[int64]bool
}

func (c *counter) ReadAt(p []byte, off int64) (int, error) {
	for b := off >> 16; b <= (off+int64(len(p))-1)>>16; b++ {
		c.blocks[b] = true
	}
	return c.r.ReadAt(p, off)
}

func TestList(t *testing.T) {
	type want struct {
		sum               []byte
		size              int64
		stored, encrypted bool
		streamable        bool
	}
	hexSum := func(s string) []byte {
		b, _ := hex.DecodeString(s)
		return b
	}
	type test struct {
		name     string
		data     []byte
		vols     []archive.Volume
		password string
		want     map[string]want
	}
	tests := []test{
		{name: "7z-single", want: map[string]want{
			"small.mkv": {hexSum("aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213"), 98304, true, false, true},
		}},
		{name: "7z-multi", want: map[string]want{
			"movie.mkv": {hexSum("27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0"), 524288, true, false, true},
		}},
		{name: "7z-aes", password: "secret", want: map[string]want{
			"movie.mkv": {hexSum("27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0"), 524288, true, true, true},
			"movie.nfo": {hexSum("7cc72d7ea57d4d9f9512071a8cfb742f27eccfff12a6fe2666d90a0a9a0b05c9"), 560, true, true, true},
		}},
		{name: "7z-solid", want: map[string]want{
			"small.mkv": {hexSum("aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213"), 98304, true, false, true},
			"movie.nfo": {hexSum("7cc72d7ea57d4d9f9512071a8cfb742f27eccfff12a6fe2666d90a0a9a0b05c9"), 560, true, false, true},
		}},
		{name: "7z-compressed", want: map[string]want{
			"text.mkv": {size: 104004},
		}},
	}
	for i := range tests {
		tests[i].data, tests[i].vols = load(t, filepath.Join("..", "testdata", tests[i].name, "movie.7z*"))
	}

	rarData, rarVols := load(t, filepath.Join("..", "testdata", "7z-rar", "movie.7z"))
	rarWant := map[string]want{}
	rarNames, _ := filepath.Glob(filepath.Join("..", "testdata", "rar5-multi", "*.rar"))
	for _, name := range rarNames {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		rarWant[filepath.Base(name)] = want{sum[:], int64(len(b)), true, false, true}
	}
	if len(rarWant) != 17 {
		t.Fatalf("found %d RAR volumes, want 17", len(rarWant))
	}
	tests = append(tests, test{"7z-rar", rarData, rarVols, "", rarWant})

	// aes7z.7z holds the files of copy.7z, each encrypted in its own folder.
	copyData, copyVols := load(t, filepath.Join("..", "..", "parser", "testdata", "copy.7z"))
	copyEntries, err := List(bytes.NewReader(copyData), copyVols, "")
	if err != nil {
		t.Fatal(err)
	}
	aesWant := map[string]want{}
	for _, e := range copyEntries {
		r := e.Ranges[0]
		sum := sha256.Sum256(copyData[r.Offset : r.Offset+r.Length])
		aesWant[e.Path] = want{sum[:], e.Size, true, true, true}
	}
	aesData, aesVols := load(t, filepath.Join("..", "..", "parser", "testdata", "aes7z.7z"))
	tests = append(tests, test{"aes7z", aesData, aesVols, "password", aesWant})

	for _, c := range []struct {
		password string
		lzma2    bool
	}{{"", false}, {"pw", false}, {"", true}} {
		password := c.password
		data, files := solid(t, password, c.lzma2)
		w := map[string]want{}
		for name, b := range files {
			sum := sha256.Sum256(b)
			w[name] = want{sum[:], int64(len(b)), true, password != "", true}
		}
		if password != "" {
			w["c.bin"] = want{size: 777, stored: true, encrypted: true}
		}
		tests = append(tests, test{fmt.Sprintf("crafted-solid-%s-%v", password, c.lzma2), data, []archive.Volume{{Name: "solid.7z", Size: int64(len(data))}}, password, w})
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &counter{r: bytes.NewReader(tt.data), blocks: map[int64]bool{}}
			entries, err := List(c, tt.vols, tt.password)
			if err != nil {
				t.Fatal(err)
			}
			if len(c.blocks) > 3 {
				t.Errorf("read %d blocks, want at most 3", len(c.blocks))
			}
			if len(entries) != len(tt.want) {
				t.Fatalf("got %d entries, want %d: %+v", len(entries), len(tt.want), entries)
			}
			for _, e := range entries {
				w, ok := tt.want[e.Path]
				if !ok {
					t.Fatalf("unexpected entry %q", e.Path)
				}
				if e.Size != w.size || e.Stored != w.stored || e.Encrypted != w.encrypted || e.Streamable() != w.streamable {
					t.Fatalf("%s: got size %d stored %v encrypted %v streamable %v, want %+v",
						e.Path, e.Size, e.Stored, e.Encrypted, e.Streamable(), w)
				}
				if !e.Streamable() {
					continue
				}
				var b []byte
				for _, r := range e.Ranges {
					b = append(b, tt.data[r.Offset:r.Offset+r.Length]...)
				}
				if e.AES != nil {
					if err := crypto.DecryptBlock(b, e.AES.Key, e.AES.IV); err != nil {
						t.Fatalf("%s: %v", e.Path, err)
					}
				}
				if sum := sha256.Sum256(b[:e.Size]); !bytes.Equal(sum[:], w.sum) {
					t.Errorf("%s: content mismatch", e.Path)
				}
			}
		})
	}
}

func TestListErrors(t *testing.T) {
	data, vols := load(t, filepath.Join("..", "testdata", "7z-aes", "movie.7z*"))
	for _, password := range []string{"", "wrong"} {
		if _, err := List(bytes.NewReader(data), vols, password); !errors.Is(err, archive.ErrPassword) {
			t.Errorf("password %q: got %v, want ErrPassword", password, err)
		}
	}
	data, vols = load(t, filepath.Join("..", "testdata", "zip-stored", "movie.zip"))
	if _, err := List(bytes.NewReader(data), vols, ""); !errors.Is(err, archive.ErrFormat) {
		t.Errorf("zip: got %v, want ErrFormat", err)
	}
}

// FuzzList feeds the body of an archive whose last n bytes are the header.
// It writes a valid start header so that mutations get past the CRC checks.
func FuzzList(f *testing.F) {
	for _, password := range []string{"", "pw"} {
		data, _ := solid(f, password, password == "")
		f.Add(data[startHeaderSize:], uint16(le.Uint64(data[20:])))
	}
	data, _ := load(f, filepath.Join("..", "..", "parser", "testdata", "copy.7z"))
	f.Add(data[startHeaderSize:], uint16(le.Uint64(data[20:])))
	f.Fuzz(func(t *testing.T, body []byte, n uint16) {
		n = min(n, uint16(len(body)))
		h := body[len(body)-int(n):]
		start := append(slices.Clone(signature), make([]byte, 26)...)
		le.PutUint64(start[12:], uint64(len(body)-len(h)))
		le.PutUint64(start[20:], uint64(len(h)))
		le.PutUint32(start[28:], crc32.ChecksumIEEE(h))
		le.PutUint32(start[8:], crc32.ChecksumIEEE(start[12:]))
		data := append(start, body...)
		List(bytes.NewReader(data), []archive.Volume{{Name: "f.7z", Size: int64(len(data))}}, "")
	})
}

func BenchmarkList(b *testing.B) {
	for _, tt := range []struct{ dir, password string }{{"7z-multi", ""}, {"7z-aes", "secret"}} {
		data, vols := load(b, filepath.Join("..", "testdata", tt.dir, "movie.7z*"))
		r := bytes.NewReader(data)
		b.Run(tt.dir+"/sevenzip", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := List(r, vols, tt.password); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tt.dir+"/javi11", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				z, err := javi.NewReaderWithPassword(r, int64(len(data)), tt.password)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := z.ListFilesWithOffsets(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
