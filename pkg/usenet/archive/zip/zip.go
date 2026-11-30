// Package zip lists the entries of ZIP archives, including ZIP64 and split
// (.z01 … .zip) archives.
package zip

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	sigLocal         = 0x04034b50
	sigCentral       = 0x02014b50
	sigEnd           = 0x06054b50
	sigEnd64         = 0x06064b50
	sigEnd64Locator  = 0x07064b50
	lenLocal         = 30
	lenCentral       = 46
	lenEnd           = 22
	lenEnd64         = 56
	lenEnd64Locator  = 20
	methodStore      = 0
	methodWinZipAES  = 99
	flagEncrypted    = 1
	extraZip64       = 0x0001
	headerReadLimit  = 16
	maxCentralBuffer = 4 << 20

	// The end record carries a comment of up to 64 KiB. The ZIP64 locator
	// and record sit right before it.
	tailSize = lenEnd + math.MaxUint16 + lenEnd64Locator + lenEnd64
)

var le = binary.LittleEndian

// List returns the files in the ZIP archive held by r, whose volumes are vols
// laid end to end. Disk N of a split archive is vols[N]. Only stored,
// unencrypted entries get Ranges; the data of the others is never read.
// password is unused: ZIP encryption cannot be streamed.
func List(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error) {
	starts := make([]int64, len(vols))
	var size int64
	for i, v := range vols {
		if v.Size < 0 || size > math.MaxInt64-v.Size {
			return nil, fmt.Errorf("zip: bad size for volume %q: %w", v.Name, archive.ErrFormat)
		}
		starts[i] = size
		size += v.Size
	}
	if size < lenEnd {
		return nil, archive.ErrFormat
	}

	tailStart := max(size-tailSize, 0)
	tail := make([]byte, size-tailStart)
	if n, err := r.ReadAt(tail, tailStart); n < len(tail) {
		return nil, fmt.Errorf("zip: read tail: %w", err)
	}
	// read returns n bytes at off, from the tail when it holds them.
	read := func(off, n int64) ([]byte, error) {
		if off < 0 || n > size-off {
			return nil, fmt.Errorf("zip: read %d bytes at %d past end: %w", n, off, archive.ErrFormat)
		}
		if off >= tailStart {
			return tail[off-tailStart : off-tailStart+n], nil
		}
		b := make([]byte, n)
		if m, err := r.ReadAt(b, off); int64(m) < n {
			return nil, fmt.Errorf("zip: read at %d: %w", off, err)
		}
		return b, nil
	}

	// Prefer an end record whose comment ends exactly at the end of the
	// archive: the comment itself may contain the signature. Fall back to the
	// last signature for archives with trailing junk.
	end, fallback := -1, -1
	for i := len(tail) - lenEnd; i >= 0; i-- {
		if le.Uint32(tail[i:]) != sigEnd {
			continue
		}
		if fallback < 0 {
			fallback = i
		}
		if i+lenEnd+int(le.Uint16(tail[i+20:])) == len(tail) {
			end = i
			break
		}
	}
	if end < 0 {
		end = fallback
	}
	if end < 0 {
		return nil, archive.ErrFormat
	}
	eocd := tail[end:]
	endPos := tailStart + int64(end)
	count := uint64(le.Uint16(eocd[10:]))
	cdSize := uint64(le.Uint32(eocd[12:]))
	cdOffset := uint64(le.Uint32(eocd[16:]))
	cdDisk := uint64(le.Uint16(eocd[6:]))
	cdEnd := endPos

	if loc, err := read(endPos-lenEnd64Locator, lenEnd64Locator); err == nil && le.Uint32(loc) == sigEnd64Locator {
		// The locator gives the record's position on its disk. A
		// self-extracting prefix shifts that, so also try the usual place
		// right before the locator.
		var rec []byte
		recDisk, recOffset := uint64(le.Uint32(loc[4:])), le.Uint64(loc[8:])
		candidates := []int64{endPos - lenEnd64Locator - lenEnd64}
		if recDisk < uint64(len(starts)) && recOffset <= math.MaxInt64-uint64(starts[recDisk]) {
			candidates = append([]int64{starts[recDisk] + int64(recOffset)}, candidates...)
		}
		for _, pos := range candidates {
			if b, err := read(pos, lenEnd64); err == nil && le.Uint32(b) == sigEnd64 {
				rec, cdEnd = b, pos
				break
			}
		}
		if rec == nil {
			return nil, fmt.Errorf("zip: ZIP64 end record not found: %w", archive.ErrFormat)
		}
		cdDisk = uint64(le.Uint32(rec[20:]))
		count = le.Uint64(rec[32:])
		cdSize = le.Uint64(rec[40:])
		cdOffset = le.Uint64(rec[48:])
	}

	if cdSize > uint64(cdEnd) || cdDisk >= uint64(len(starts)) || cdOffset > math.MaxInt64-uint64(starts[cdDisk]) {
		return nil, fmt.Errorf("zip: bad central directory: %w", archive.ErrFormat)
	}
	cdStart := cdEnd - int64(cdSize)
	// The central directory is located from the end record rather than from
	// its declared offset, so data prepended to the archive (a
	// self-extracting stub) is measured and applied to every offset.
	shift := cdStart - starts[cdDisk] - int64(cdOffset)
	if shift < 0 {
		return nil, fmt.Errorf("zip: central directory offset past its position: %w", archive.ErrFormat)
	}

	fromTail := max(cdStart, tailStart)
	head := io.NewSectionReader(r, cdStart, fromTail-cdStart)
	cd := io.MultiReader(
		bufio.NewReaderSize(head, int(min(head.Size(), maxCentralBuffer))),
		bytes.NewReader(tail[fromTail-tailStart:cdEnd-tailStart]),
	)

	type local struct {
		entry  int
		header int64
		packed int64
	}
	var (
		entries = make([]archive.Entry, 0, min(count, cdSize/lenCentral))
		locals  []local
		fixed   [lenCentral]byte
		buf     []byte
		n       uint64
	)
	for ; ; n++ {
		if _, err := io.ReadFull(cd, fixed[:]); err == io.EOF {
			break
		} else if err != nil {
			if err == io.ErrUnexpectedEOF {
				err = archive.ErrFormat
			}
			return nil, fmt.Errorf("zip: central directory entry %d: %w", n, err)
		}
		h := fixed[:]
		if le.Uint32(h) != sigCentral {
			return nil, fmt.Errorf("zip: central directory entry %d: %w", n, archive.ErrFormat)
		}
		flags, method := le.Uint16(h[8:]), le.Uint16(h[10:])
		packed, unpacked := uint64(le.Uint32(h[20:])), uint64(le.Uint32(h[24:]))
		nameLen, extraLen, commentLen := int(le.Uint16(h[28:])), int(le.Uint16(h[30:])), int(le.Uint16(h[32:]))
		disk, offset := uint64(le.Uint16(h[34:])), uint64(le.Uint32(h[42:]))

		buf = slices.Grow(buf[:0], nameLen+extraLen+commentLen)[:nameLen+extraLen+commentLen]
		if _, err := io.ReadFull(cd, buf); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				err = archive.ErrFormat
			}
			return nil, fmt.Errorf("zip: central directory entry %d: %w", n, err)
		}
		name := strings.ReplaceAll(strings.ToValidUTF8(string(buf[:nameLen]), "�"), `\`, "/")

		// The ZIP64 extra field holds, in this order, only the values whose
		// fixed field is saturated.
		for extra := buf[nameLen : nameLen+extraLen]; len(extra) >= 4; {
			id, l := le.Uint16(extra), int(le.Uint16(extra[2:]))
			extra = extra[4:]
			if l > len(extra) {
				return nil, fmt.Errorf("zip: extra field of %q: %w", name, archive.ErrFormat)
			}
			if id == extraZip64 {
				f := extra[:l]
				for _, v := range []*uint64{&unpacked, &packed, &offset} {
					if *v == math.MaxUint32 && len(f) >= 8 {
						*v, f = le.Uint64(f), f[8:]
					}
				}
				if disk == math.MaxUint16 && len(f) >= 4 {
					disk = uint64(le.Uint32(f))
				}
			}
			extra = extra[l:]
		}

		if strings.HasSuffix(name, "/") {
			continue
		}
		if unpacked > math.MaxInt64 || packed > math.MaxInt64 {
			return nil, fmt.Errorf("zip: size of %q: %w", name, archive.ErrFormat)
		}
		e := archive.Entry{
			Path:      name,
			Size:      int64(unpacked),
			Stored:    method == methodStore,
			Encrypted: flags&flagEncrypted != 0 || method == methodWinZipAES,
		}
		if e.Streamable() {
			if packed != unpacked || disk >= uint64(len(starts)) || offset > math.MaxInt64-uint64(starts[disk]+shift) {
				return nil, fmt.Errorf("zip: header of %q: %w", name, archive.ErrFormat)
			}
			locals = append(locals, local{len(entries), starts[disk] + shift + int64(offset), int64(packed)})
		}
		entries = append(entries, e)
	}
	// Writers without ZIP64 store the entry count modulo 65536.
	if uint16(n) != uint16(count) {
		return nil, fmt.Errorf("zip: %d central directory entries, end record says %d: %w", n, count, archive.ErrFormat)
	}

	// Each local header can hold a different extra field than its central
	// copy, so the data offset is only known after reading it.
	var g errgroup.Group
	g.SetLimit(headerReadLimit)
	for _, l := range locals {
		g.Go(func() error {
			h, err := read(l.header, lenLocal)
			if err != nil {
				return err
			}
			e := &entries[l.entry]
			if le.Uint32(h) != sigLocal {
				return fmt.Errorf("zip: local header of %q: %w", e.Path, archive.ErrFormat)
			}
			data := l.header + lenLocal + int64(le.Uint16(h[26:])) + int64(le.Uint16(h[28:]))
			if l.packed > size-data {
				return fmt.Errorf("zip: data of %q past end: %w", e.Path, archive.ErrFormat)
			}
			e.Ranges = []archive.Range{{Offset: data, Length: l.packed}}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return entries, nil
}
