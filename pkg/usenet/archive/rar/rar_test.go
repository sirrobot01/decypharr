package rar

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	movieHash = "27837fdd58b4822b55580af0f50d7f291847bb5d32bd820426beef666c3035e0"
	smallHash = "aecd15affacb304fc748f7d51af648bde5e429778b7a3a5e9a63680d1f6ef213"
)

// volumeReader counts the volumes that ReadAt touches.
type volumeReader struct {
	*bytes.Reader
	starts []int64

	mu      sync.Mutex
	touched map[int]bool
}

func (r *volumeReader) ReadAt(p []byte, off int64) (int, error) {
	i, found := slices.BinarySearch(r.starts, off)
	if !found {
		i--
	}
	r.mu.Lock()
	r.touched[i] = true
	r.mu.Unlock()
	return r.Reader.ReadAt(p, off)
}

func load(t testing.TB, dir string, shuffle bool) (*volumeReader, []archive.Volume) {
	t.Helper()
	des, err := os.ReadDir(filepath.Join("..", "testdata", dir))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(des))
	for _, de := range des {
		names = append(names, de.Name())
	}
	// RAR4 names its first volume .rar and the others .r00, .r01, ….
	if i := slices.IndexFunc(names, func(n string) bool { return filepath.Ext(n) == ".rar" }); i > 0 {
		first := names[i]
		names = slices.Insert(slices.Delete(names, i, i+1), 0, first)
	}
	if shuffle {
		rand.New(rand.NewPCG(1, 2)).Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	}
	var all []byte
	var vols []archive.Volume
	var starts []int64
	for _, name := range names {
		b, err := os.ReadFile(filepath.Join("..", "testdata", dir, name))
		if err != nil {
			t.Fatal(err)
		}
		starts = append(starts, int64(len(all)))
		all = append(all, b...)
		vols = append(vols, archive.Volume{Name: name, Size: int64(len(b))})
	}
	return &volumeReader{Reader: bytes.NewReader(all), starts: starts, touched: map[int]bool{}}, vols
}

func TestList(t *testing.T) {
	nfo := sha256.Sum256(bytes.Repeat([]byte("release notes\n"), 40))
	tests := []struct {
		dir      string
		password string
		shuffle  bool
		want     map[string]string // path to sha256 of the streamed bytes, "" when not streamable
		read     int               // volumes read, 0 to skip the check
		err      error
	}{
		{dir: "rar5-multi", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar5-multi", shuffle: true, want: map[string]string{"movie.mkv": movieHash}},
		{dir: "rar5-files", want: map[string]string{"small.mkv": smallHash, "movie.nfo": hex.EncodeToString(nfo[:])}},
		{dir: "rar5-aes", password: "secret", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar5-aes", want: map[string]string{"movie.mkv": ""}},
		{dir: "rar5-aes", password: "wrong", err: archive.ErrPassword},
		{dir: "rar5-hp", password: "secret", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar5-hp", err: archive.ErrPassword},
		{dir: "rar5-hp", password: "wrong", err: archive.ErrPassword},
		{dir: "rar5-compressed", want: map[string]string{"text.mkv": ""}},
		{dir: "rar4-multi", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar4-aes", password: "secret", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar4-aes", want: map[string]string{"movie.mkv": ""}},
		{dir: "rar4-hp", password: "secret", want: map[string]string{"movie.mkv": movieHash}, read: 5},
		{dir: "rar4-hp", err: archive.ErrPassword},
		{dir: "rar4-hp", password: "wrong", err: archive.ErrPassword},
		{dir: "rar4-hp-long", password: "0123456789abcdefghijklmnopqrstuvwxyz", want: map[string]string{"movie.nfo": hex.EncodeToString(nfo[:])}},
		{dir: "7z-single", err: archive.ErrFormat},
	}
	for _, tt := range tests {
		name := tt.dir + "/" + tt.password
		if tt.shuffle {
			name += "/shuffled"
		}
		t.Run(name, func(t *testing.T) {
			r, vols := load(t, tt.dir, tt.shuffle)
			entries, err := List(r, vols, tt.password)
			if !errors.Is(err, tt.err) {
				t.Fatalf("List error = %v, want %v", err, tt.err)
			}
			if err != nil {
				return
			}
			if tt.read > 0 && len(r.touched) != tt.read {
				t.Errorf("read %d of %d volumes, want %d", len(r.touched), len(vols), tt.read)
			}

			got := map[string]string{}
			for _, e := range entries {
				if e.Encrypted != (strings.HasSuffix(tt.dir, "-aes") || strings.Contains(tt.dir, "-hp")) || e.Stored != (tt.dir != "rar5-compressed") {
					t.Errorf("%s: Encrypted = %v, Stored = %v", e.Path, e.Encrypted, e.Stored)
				}
				if !e.Streamable() {
					got[e.Path] = ""
					continue
				}
				var b []byte
				for _, rg := range e.Ranges {
					p := make([]byte, rg.Length)
					if _, err := r.Reader.ReadAt(p, rg.Offset); err != nil {
						t.Fatal(err)
					}
					b = append(b, p...)
				}
				if e.AES != nil {
					if err := crypto.DecryptBlock(b, e.AES.Key, e.AES.IV); err != nil {
						t.Fatalf("%s: decrypt %d bytes: %v", e.Path, len(b), err)
					}
				}
				if int64(len(b)) < e.Size {
					t.Fatalf("%s: ranges hold %d bytes, size is %d", e.Path, len(b), e.Size)
				}
				sum := sha256.Sum256(b[:e.Size])
				got[e.Path] = hex.EncodeToString(sum[:])
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("entries = %v, want %v", got, tt.want)
			}

			// Inference must give exactly what parsing every volume gives.
			l := &lister{r: r, vols: vols, starts: r.starts, password: tt.password,
				keys: map[[17]byte]func() *crypto.DerivedKeys{}, keys3: map[[salt4Size]byte]func() archive.AES{}}
			vs := make([]*volume, len(vols))
			all := make([]int, len(vols))
			for i := range all {
				all[i] = i
			}
			if err := l.parse(vs, all); err != nil {
				t.Fatal(err)
			}
			full, err := l.merge(vs)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(entries, full) {
				t.Errorf("inferred entries differ from a full parse:\n%+v\n%+v", entries, full)
			}
		})
	}
}

func FuzzList(f *testing.F) {
	for _, dir := range []string{"rar5-files", "rar5-compressed"} {
		r, _ := load(f, dir, false)
		b := make([]byte, r.Size())
		r.Reader.ReadAt(b, 0)
		f.Add(b[:min(len(b), 4096)], uint8(0))
	}
	r, vols := load(f, "rar4-multi", false)
	b := make([]byte, 0, 8<<10)
	for i, v := range vols[:6] {
		p := make([]byte, min(v.Size, 1024))
		r.Reader.ReadAt(p, r.starts[i])
		b = append(b, p...)
	}
	f.Add(b, uint8(5))
	f.Fuzz(func(t *testing.T, data []byte, split uint8) {
		n := int(split%8) + 1
		vols := make([]archive.Volume, n)
		for i := range vols {
			vols[i].Size = int64(len(data)*(i+1)/n - len(data)*i/n)
		}
		List(bytes.NewReader(data), vols, "")
	})
}
