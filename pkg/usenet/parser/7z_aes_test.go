package parser

import (
	"bytes"
	"os"
	"testing"

	"github.com/javi11/sevenzip"
	"github.com/sirrobot01/decypharr/internal/crypto"
)

// open7z opens a 7z fixture and returns its files and raw bytes. The
// fixtures come from github.com/javi11/sevenzip: aes7z.7z holds the files of
// copy.7z, stored and encrypted with the password "password".
func open7z(t *testing.T, name, password string) ([]sevenzip.FileInfo, []byte) {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	r, err := sevenzip.NewReaderWithPassword(bytes.NewReader(data), int64(len(data)), password)
	if err != nil {
		t.Fatal(err)
	}
	files, err := r.ListFilesWithOffsets()
	if err != nil {
		t.Fatal(err)
	}
	return files, data
}

func TestSevenZipAESDecryptsStoredFiles(t *testing.T) {
	plainFiles, plain := open7z(t, "copy.7z", "")
	want := make(map[string][]byte)
	for _, f := range plainFiles {
		want[f.Name] = plain[f.Offset : f.Offset+int64(f.Size)]
	}

	files, archive := open7z(t, "aes7z.7z", "password")
	for _, f := range files {
		if !f.Encrypted || f.Compressed {
			t.Fatalf("%s: encrypted=%v compressed=%v, want a stored encrypted file", f.Name, f.Encrypted, f.Compressed)
		}
		key, iv, err := sevenZipAES(bytes.NewReader(archive), f, f.Offset, "password")
		if err != nil {
			t.Fatal(err)
		}
		padded := (int64(f.Size) + crypto.BlockSize - 1) / crypto.BlockSize * crypto.BlockSize
		got := bytes.Clone(archive[f.Offset : f.Offset+padded])
		if err := crypto.DecryptBlock(got, key, iv); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got[:f.Size], want[f.Name]) {
			t.Errorf("%s: decrypted data does not match the plain copy", f.Name)
		}
	}
}

func TestSevenZipAESNeedsPassword(t *testing.T) {
	files, archive := open7z(t, "aes7z.7z", "password")
	if _, _, err := sevenZipAES(bytes.NewReader(archive), files[0], files[0].Offset, ""); err == nil {
		t.Fatal("no error without a password")
	}
}
