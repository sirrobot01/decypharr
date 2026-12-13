package zip

import (
	stdzip "archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

func load(t testing.TB, dir string) (*bytes.Reader, []archive.Volume) {
	t.Helper()
	// Glob sorts .z01 … .z08 before .zip, which is the disk order.
	names, err := filepath.Glob(filepath.Join("..", "testdata", dir, "*.z*"))
	if err != nil || len(names) == 0 {
		t.Fatalf("no volumes in %s: %v", dir, err)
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
	return bytes.NewReader(data), vols
}

func TestList(t *testing.T) {
	type want struct {
		sha256            string
		stored, encrypted bool
		size              int64
	}
	tests := []struct {
		dir  string
		want map[string]want
	}{
		{"zip-stored", map[string]want{
			"small.mkv": {"aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213", true, false, 98304},
			"movie.nfo": {"7cc72d7ea57d4d9f9512071a8cfb742f27eccfff12a6fe2666d90a0a9a0b05c9", true, false, 560},
		}},
		{"zip-split", map[string]want{
			"movie.mkv": {"27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0", true, false, 524288},
		}},
		{"zip-crypt", map[string]want{
			"small.mkv": {"", true, true, 98304},
		}},
		{"zip-deflate", map[string]want{
			"movie.nfo": {"", false, false, 560},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.dir, func(t *testing.T) {
			r, vols := load(t, tt.dir)
			entries, err := List(r, vols, "")
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != len(tt.want) {
				t.Fatalf("got %d entries, want %d", len(entries), len(tt.want))
			}
			for _, e := range entries {
				w, ok := tt.want[e.Path]
				if !ok {
					t.Fatalf("unexpected entry %q", e.Path)
				}
				if e.Size != w.size || e.Stored != w.stored || e.Encrypted != w.encrypted {
					t.Errorf("%s: size=%d stored=%v encrypted=%v, want %d %v %v", e.Path, e.Size, e.Stored, e.Encrypted, w.size, w.stored, w.encrypted)
				}
				if e.Streamable() != (w.sha256 != "") {
					t.Fatalf("%s: streamable=%v", e.Path, e.Streamable())
				}
				if !e.Streamable() {
					continue
				}
				h := sha256.New()
				for _, rg := range e.Ranges {
					b := make([]byte, rg.Length)
					if _, err := r.ReadAt(b, rg.Offset); err != nil {
						t.Fatal(err)
					}
					h.Write(b)
				}
				if got := hex.EncodeToString(h.Sum(nil)); got != w.sha256 {
					t.Errorf("%s: sha256 %s, want %s", e.Path, got, w.sha256)
				}
			}
		})
	}
}

// More than 65535 entries makes archive/zip write the ZIP64 end records.
func TestListCentralDirectoryLargerThanTail(t *testing.T) {
	var buf bytes.Buffer
	w := stdzip.NewWriter(&buf)
	const files = 70000
	for i := range files {
		f, err := w.CreateHeader(&stdzip.FileHeader{Name: fmt.Sprintf("dir/%05d.mkv", i), Method: stdzip.Store})
		if err != nil {
			t.Fatal(err)
		}
		f.Write([]byte{byte(i), byte(i >> 8)})
	}
	if _, err := w.Create("dir/"); err != nil {
		t.Fatal(err)
	}
	if err := w.SetComment("comment with a false PK\x05\x06 signature"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	r := bytes.NewReader(buf.Bytes())
	entries, err := List(r, []archive.Volume{{Name: "a.zip", Size: int64(buf.Len())}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != files {
		t.Fatalf("got %d entries, want %d", len(entries), files)
	}
	for i, e := range entries {
		if want := fmt.Sprintf("dir/%05d.mkv", i); e.Path != want || !e.Streamable() || len(e.Ranges) != 1 {
			t.Fatalf("entry %d = %+v", i, e)
		}
		var b [2]byte
		if _, err := r.ReadAt(b[:], e.Ranges[0].Offset); err != nil || b != [2]byte{byte(i), byte(i >> 8)} {
			t.Fatalf("entry %d data = %v, %v", i, b, err)
		}
	}
}

func TestListNotZip(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "testdata", "media", "movie.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := List(bytes.NewReader(b), []archive.Volume{{Name: "movie.mkv", Size: int64(len(b))}}, ""); !errors.Is(err, archive.ErrFormat) {
		t.Fatalf("err = %v, want ErrFormat", err)
	}
}

func FuzzList(f *testing.F) {
	for _, dir := range []string{"zip-stored", "zip-crypt", "zip-deflate"} {
		r, _ := load(f, dir)
		b := make([]byte, r.Size())
		r.ReadAt(b, 0)
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		r := bytes.NewReader(b)
		entries, err := List(r, []archive.Volume{{Name: "f.zip", Size: int64(len(b))}}, "")
		if err != nil {
			return
		}
		for _, e := range entries {
			for _, rg := range e.Ranges {
				if rg.Offset < 0 || rg.Length < 0 || rg.Offset+rg.Length > int64(len(b)) {
					t.Fatalf("range %+v outside %d bytes", rg, len(b))
				}
			}
		}
	})
}
