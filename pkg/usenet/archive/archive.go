// Package archive lists the entries of RAR, 7z and ZIP archives read from
// volumes laid end to end. It reports where each entry's packed data lives,
// so a stored entry can be streamed straight from the archive bytes.
package archive

import "errors"

// Volume is one file of an archive. Offsets in an Entry count from the start
// of the first volume, with all volumes laid end to end in order.
type Volume struct {
	Name string
	Size int64
}

// Range is a run of an entry's packed data.
type Range struct {
	Offset int64
	Length int64
}

// AES holds the AES-256-CBC key and IV that decrypt an entry's packed data
// from its first byte.
type AES struct {
	Key []byte
	IV  []byte
}

// Entry is a file inside an archive.
type Entry struct {
	Path string
	// Size is the unpacked size.
	Size int64
	// Ranges hold the packed data in order. For an encrypted entry they also
	// cover the AES padding after Size.
	Ranges []Range
	// Stored is true when the data is not compressed.
	Stored bool
	// Encrypted is true when the data is encrypted. AES is set when the
	// encryption is supported and the password is known.
	Encrypted bool
	AES       *AES
}

// Streamable reports whether the entry can be served from its packed bytes.
func (e Entry) Streamable() bool {
	return e.Stored && (!e.Encrypted || e.AES != nil)
}

var (
	// ErrFormat means the data is not an archive of the expected format.
	ErrFormat = errors.New("archive: unknown format")
	// ErrPassword means the archive needs a password that was not given or
	// is wrong.
	ErrPassword = errors.New("archive: password required or incorrect")
)
