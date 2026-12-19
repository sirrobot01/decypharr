package rar

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

// rawVolumes returns the volumes of a test set as separate byte slices, in
// volume order.
func rawVolumes(t *testing.T, dir string) [][]byte {
	t.Helper()
	r, vols := load(t, dir, false)
	out := make([][]byte, len(vols))
	for i, v := range vols {
		out[i] = make([]byte, v.Size)
		if _, err := r.Reader.ReadAt(out[i], r.starts[i]); err != nil && err != io.EOF {
			t.Fatal(err)
		}
	}
	return out
}

// listVolumes lists volumes laid end to end under the given names and returns
// the sha256 of each streamable entry.
func listVolumes(t *testing.T, data [][]byte, names []string) (map[string]string, error) {
	t.Helper()
	var all []byte
	vols := make([]archive.Volume, len(data))
	for i, b := range data {
		all = append(all, b...)
		vols[i] = archive.Volume{Name: names[i], Size: int64(len(b))}
	}
	r := bytes.NewReader(all)
	entries, err := List(r, vols, "")
	if err != nil {
		return nil, err
	}
	got := map[string]string{}
	for _, e := range entries {
		var b []byte
		for _, rg := range e.Ranges {
			p := make([]byte, rg.Length)
			if _, err := r.ReadAt(p, rg.Offset); err != nil {
				t.Fatal(err)
			}
			b = append(b, p...)
		}
		sum := sha256.Sum256(b[:e.Size])
		got[e.Path] = hex.EncodeToString(sum[:])
	}
	return got, nil
}

// obfuscated names the volumes the way obfuscated posts do: nothing in the
// name gives the volume number.
func obfuscated(n int) []string {
	names := make([]string, n)
	for i := range names {
		sum := sha256.Sum256([]byte{byte(i)})
		names[i] = hex.EncodeToString(sum[:8])
	}
	return names
}

func swap(data [][]byte, i, j int) [][]byte {
	out := append([][]byte(nil), data...)
	out[i], out[j] = out[j], out[i]
	return out
}

func TestListOrdersByHeaderNumber(t *testing.T) {
	for _, dir := range []string{"rar5-multi", "rar4-multi"} {
		t.Run(dir, func(t *testing.T) {
			vols := rawVolumes(t, dir)
			// Volumes 7 and 8 are not among the sampled ones, so only their
			// own headers can tell they are swapped.
			got, err := listVolumes(t, swap(vols, 7, 8), obfuscated(len(vols)))
			if err != nil {
				t.Fatal(err)
			}
			if got["movie.mkv"] != movieHash {
				t.Errorf("movie.mkv = %s, want %s", got["movie.mkv"], movieHash)
			}
		})
	}
}

func TestListMissingVolume(t *testing.T) {
	for _, names := range []string{"named", "obfuscated"} {
		t.Run(names, func(t *testing.T) {
			vols := rawVolumes(t, "rar5-multi")
			var n []string
			for i := range vols {
				n = append(n, fmt.Sprintf("movie.part%02d.rar", i+1))
			}
			if names == "obfuscated" {
				n = obfuscated(len(vols))
			}
			vols = append(vols[:9:9], vols[10:]...)
			n = append(n[:9:9], n[10:]...)
			if _, err := listVolumes(t, vols, n); !errors.Is(err, archive.ErrFormat) {
				t.Fatalf("List error = %v, want a format error", err)
			}
		})
	}
}

func TestListRepeatedVolume(t *testing.T) {
	vols := rawVolumes(t, "rar5-multi")
	// The same volume posted twice is read once.
	repeated := append(append(append([][]byte(nil), vols[:6]...), vols[5]), vols[6:]...)
	got, err := listVolumes(t, repeated, obfuscated(len(repeated)))
	if err != nil {
		t.Fatal(err)
	}
	if got["movie.mkv"] != movieHash {
		t.Errorf("movie.mkv = %s, want %s", got["movie.mkv"], movieHash)
	}

	// Two different volumes with the same number cannot be told apart.
	other := bytes.Clone(vols[5])
	other[len(other)/2] ^= 0xff
	other[100] ^= 0xff
	conflict := append(append(append([][]byte(nil), vols[:6]...), other), vols[6:]...)
	if _, err := listVolumes(t, conflict, obfuscated(len(conflict))); !errors.Is(err, archive.ErrFormat) {
		t.Fatalf("List error = %v, want a format error", err)
	}
}

func TestNameVolume(t *testing.T) {
	for name, want := range map[string]int{
		"movie.part01.rar": 0, "movie.part10.rar": 9, "movie.PART002.RAR": 1,
		"movie.rar": 0, "movie.r00": 1, "movie.r99": 100, "movie.s00": 101,
	} {
		if got, ok := nameVolume(name); !ok || got != want {
			t.Errorf("nameVolume(%q) = %d, %v, want %d", name, got, ok, want)
		}
	}
	for _, name := range []string{"movie.mkv", "3f9a1c0b7e", "movie.part00.rar"} {
		if _, ok := nameVolume(name); ok {
			t.Errorf("nameVolume(%q) gave a number", name)
		}
	}
}
