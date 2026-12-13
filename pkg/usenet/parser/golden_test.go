package parser

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/config"
	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/storage"
)

var update = flag.Bool("update", false, "rewrite golden files")

const articleSize = 8 << 10

type article struct {
	body []byte
	meta nntp.YencMetadata
}

// memBackend serves fixture files as multipart yEnc posts split into
// articleSize decoded bytes per article.
type memBackend struct {
	articles map[string]article
	latency  time.Duration
	fetches  atomic.Int64
	bytes    atomic.Int64
}

func (b *memBackend) Fetch(ctx context.Context, id string) ([]byte, *nntp.YencMetadata, error) {
	if b.latency > 0 {
		select {
		case <-time.After(b.latency):
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	a, ok := b.articles[strings.Trim(id, "<>")]
	if !ok {
		return nil, nil, &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430, Message: "no such article"}
	}
	b.fetches.Add(1)
	b.bytes.Add(int64(len(a.body)))
	meta := a.meta
	return a.body, &meta, nil
}

func (b *memBackend) Stat(_ context.Context, id string) error {
	if _, ok := b.articles[strings.Trim(id, "<>")]; !ok {
		return &nntp.Error{Type: nntp.ErrorTypeArticleNotFound, Code: 430, Message: "no such article"}
	}
	return nil
}

type goldenCase struct {
	dir      string
	password string
	// obfuscate gives every file a random name; partly only every other one,
	// starting with the second.
	obfuscate, partly bool
}

func (c goldenCase) name() string {
	switch {
	case c.partly:
		return c.dir + "-partly-obfuscated"
	case c.obfuscate:
		return c.dir + "-obfuscated"
	}
	return c.dir
}

var goldenCases = []goldenCase{
	{dir: "rar5-multi"},
	{dir: "rar5-multi", obfuscate: true},
	{dir: "rar5-files"},
	{dir: "rar5-aes", password: "secret"},
	{dir: "rar5-hp", password: "secret"},
	{dir: "rar5-compressed"},
	{dir: "rar4-multi"},
	{dir: "rar4-aes", password: "secret"},
	{dir: "rar4-hp", password: "secret"},
	{dir: "7z-single"},
	{dir: "7z-multi"},
	{dir: "7z-multi", obfuscate: true},
	{dir: "7z-firstsmall"},
	{dir: "7z-multi", partly: true},
	{dir: "7z-aes", password: "secret"},
	{dir: "7z-solid"},
	{dir: "7z-compressed"},
	{dir: "7z-rar"},
	{dir: "zip-stored"},
	{dir: "zip-split"},
	{dir: "zip-split", obfuscate: true},
	{dir: "zip-crypt", password: "secret"},
	{dir: "zip-deflate"},
	{dir: "media"},
}

// newFixture posts every file of a fixture case to an in-memory backend and
// returns the backend with a matching NZB document.
func newFixture(tb testing.TB, c goldenCase) (*memBackend, []byte) {
	tb.Helper()
	dir := filepath.Join("..", "archive", "testdata", c.dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		tb.Fatal(err)
	}
	backend := &memBackend{articles: make(map[string]article)}
	var nzb strings.Builder
	nzb.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">` + "\n")
	if c.password != "" {
		fmt.Fprintf(&nzb, "  <head><meta type=\"password\">%s</meta></head>\n", html.EscapeString(c.password))
	}
	for i, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			tb.Fatal(err)
		}
		name := entry.Name()
		if c.obfuscate || c.partly && i%2 == 1 {
			name = fmt.Sprintf("%x", md5.Sum([]byte(c.dir+"/"+entry.Name())))[:10+i*7%23]
		}
		total := (len(data) + articleSize - 1) / articleSize
		fmt.Fprintf(&nzb, "  <file poster=\"poster@example.com\" date=\"1700000000\" subject=\"%s\">\n",
			html.EscapeString(fmt.Sprintf(`[%d/%d] - "%s" yEnc (1/%d)`, i+1, len(entries), name, total)))
		nzb.WriteString("    <groups><group>alt.binaries.test</group></groups>\n    <segments>\n")
		for part := range total {
			offset := part * articleSize
			body := data[offset:min(offset+articleSize, len(data))]
			sum := md5.Sum(fmt.Appendf(nil, "%s/%s/%d", c.dir, name, part))
			id := hex.EncodeToString(sum[:8]) + "@golden"
			backend.articles[id] = article{body: body, meta: nntp.YencMetadata{
				Name:     name,
				Size:     int64(len(data)),
				Part:     int64(part + 1),
				Total:    int64(total),
				Offset:   int64(offset),
				PartSize: int64(len(body)),
				Begin:    int64(offset + 1),
				End:      int64(offset + len(body)),
			}}
			fmt.Fprintf(&nzb, "      <segment bytes=\"%d\" number=\"%d\">%s</segment>\n", len(body)+len(body)/32+128, part+1, id)
		}
		nzb.WriteString("    </segments>\n  </file>\n")
	}
	nzb.WriteString("</nzb>\n")
	return backend, []byte(nzb.String())
}

type goldenFile struct {
	Name         string   `json:"name"`
	InternalPath string   `json:"internal_path,omitempty"`
	Size         int64    `json:"size"`
	FileType     string   `json:"file_type"`
	Stored       bool     `json:"stored"`
	Encrypted    bool     `json:"encrypted"`
	Key          string   `json:"key,omitempty"`
	IV           string   `json:"iv,omitempty"`
	SHA256       string   `json:"sha256"`
	Segments     []string `json:"segments"`
}

func TestParseGolden(t *testing.T) {
	config.Reset()
	config.SetConfigPath(t.TempDir())
	_ = config.Get()

	for _, c := range goldenCases {
		t.Run(c.name(), func(t *testing.T) {
			backend, document := newFixture(t, c)
			p := NewParserWithSource(newArticleBroker(backend, 8, 128<<20), 8, zerolog.Nop())
			nzb, groups, err := p.Parse(t.Context(), "movie.nzb", document)
			if err == nil {
				nzb, err = p.Process(t.Context(), nzb, groups)
			}

			var summary any
			if err != nil {
				summary = map[string]string{"error": err.Error()}
			} else {
				files := make([]goldenFile, 0, len(nzb.Files))
				for _, f := range nzb.Files {
					segments := slices.SortedFunc(slices.Values(f.Segments), func(a, b storage.NZBSegment) int {
						return cmp.Compare(a.StartOffset, b.StartOffset)
					})
					var content []byte
					for _, s := range segments {
						body := backend.articles[strings.Trim(s.MessageID, "<>")].body
						start := min(max(s.SegmentDataStart, 0), int64(len(body)))
						content = append(content, body[start:min(start+s.Bytes, int64(len(body)))]...)
					}
					if f.IsEncrypted && len(f.EncryptionKey) > 0 {
						padded := min((f.Size+15)&^15, int64(len(content))&^15)
						content = content[:padded]
						if err := crypto.DecryptBlock(content, f.EncryptionKey, f.EncryptionIV); err != nil {
							t.Fatalf("decrypt %s: %v", f.Name, err)
						}
					}
					sum := sha256.Sum256(content[:min(f.Size, int64(len(content)))])

					g := goldenFile{
						Name:         f.Name,
						InternalPath: f.InternalPath,
						Size:         f.Size,
						FileType:     string(f.FileType),
						Stored:       f.IsStored,
						Encrypted:    f.IsEncrypted,
						Key:          hex.EncodeToString(f.EncryptionKey),
						IV:           hex.EncodeToString(f.EncryptionIV),
						SHA256:       hex.EncodeToString(sum[:]),
					}
					for _, s := range f.Segments {
						g.Segments = append(g.Segments, fmt.Sprintf("%s %d %d %d %d", s.MessageID, s.Bytes, s.StartOffset, s.EndOffset, s.SegmentDataStart))
					}
					files = append(files, g)
				}
				slices.SortFunc(files, func(a, b goldenFile) int {
					return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.InternalPath, b.InternalPath))
				})
				summary = files
			}

			got, err := json.MarshalIndent(summary, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", "golden", c.name()+".json")
			if *update {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if bytes.Equal(got, want) {
				return
			}
			gotLines, wantLines := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
			for i := range max(len(gotLines), len(wantLines)) {
				var g, w string
				if i < len(gotLines) {
					g = gotLines[i]
				}
				if i < len(wantLines) {
					w = wantLines[i]
				}
				if g != w {
					t.Fatalf("%s differs at line %d:\n got: %s\nwant: %s", path, i+1, g, w)
				}
			}
		})
	}
}

func BenchmarkParse(b *testing.B) {
	config.Reset()
	config.SetConfigPath(b.TempDir())
	_ = config.Get()

	for _, c := range goldenCases {
		b.Run(c.name(), func(b *testing.B) {
			backend, document := newFixture(b, c)
			backend.latency = 20 * time.Millisecond
			for b.Loop() {
				p := NewParserWithSource(newArticleBroker(backend, 8, 128<<20), 8, zerolog.Nop())
				nzb, groups, err := p.Parse(b.Context(), "movie.nzb", document)
				if err == nil {
					_, err = p.Process(b.Context(), nzb, groups)
				}
				if err != nil {
					b.Logf("%s: %v", c.name(), err)
				}
			}
			b.ReportMetric(float64(backend.fetches.Load())/float64(b.N), "articles/op")
			b.ReportMetric(float64(backend.bytes.Load())/float64(b.N)/1e6, "MB/op")
		})
	}
}
