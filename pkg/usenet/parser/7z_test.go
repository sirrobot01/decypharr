package parser

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/sirrobot01/decypharr/internal/nntp"
	"github.com/sirrobot01/decypharr/pkg/usenet/manifest"
)

type archiveArticle []byte

func (a archiveArticle) Fetch(_ context.Context, _ string) ([]byte, *nntp.YencMetadata, error) {
	size := int64(len(a))
	return a, &nntp.YencMetadata{Size: size, PartSize: size}, nil
}

func (archiveArticle) Stat(context.Context, string) error { return nil }

func TestSevenZParserEncryptedContents(t *testing.T) {
	// Both archives contain the same 17-byte video.mkv fixture, stored with 7-Zip
	// -mx=0. The encrypted archive also uses -pfixture-password -mhe=on.
	for _, tc := range []struct {
		name      string
		password  string
		encrypted bool
	}{
		{"encrypted", "fixture-password", true},
		{"unencrypted", "fixture-password", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filename := tc.name + ".7z"
			body, err := os.ReadFile(filepath.Join("testdata", filename))
			if err != nil {
				t.Fatal(err)
			}
			size := int64(len(body))
			group := &FileGroup{
				Files: []manifest.File{{
					Filename: filename,
					Segments: []manifest.Segment{{Number: 1, MessageID: "archive@example"}},
				}},
				metadata: &fileAnalysisResult{fileSize: size, lastFileSize: size, segmentSize: size},
			}
			broker := newArticleBroker(archiveArticle(body), 1, 1<<20)
			parser := NewSevenZParser(broker, 1, zerolog.Nop())
			files, err := parser.Process(t.Context(), group, tc.password)
			if tc.encrypted {
				if err == nil || !strings.Contains(err.Error(), `7z file "video.mkv" has encrypted contents`) || len(files) != 0 {
					t.Fatalf("encrypted archive returned %d files and error %v", len(files), err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != 1 || files[0].Name != "video.mkv" || files[0].Size != 17 || !files[0].IsStored {
				t.Fatalf("unexpected file mapping: %+v", files)
			}
		})
	}
}
