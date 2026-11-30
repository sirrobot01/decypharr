// Package sevenzip lists the entries of 7z archives. It reads only the start
// header and the header at the end of the archive, never the file data.
package sevenzip

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"slices"

	"github.com/ulikunitz/xz/lzma"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	startHeaderSize = 32
	maxHeaderSize   = 64 << 20
	// 7-Zip refuses more than 2^24 key derivation rounds. The value 0x3f
	// selects a raw key without hashing, which 7-Zip no longer writes.
	maxKDFCycles = 24

	methodCopy  = 0x00
	methodLZMA2 = 0x21
	methodLZMA  = 0x030101
	methodAES   = 0x06f10701
)

var (
	le         = binary.LittleEndian
	signature  = []byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}
	errCorrupt = fmt.Errorf("7z: corrupt header: %w", archive.ErrFormat)
)

// List returns the files in the 7z archive held by r, whose volumes are vols
// laid end to end. Directories and empty files are left out. Only entries of
// stored folders get Ranges; for compressed entries Ranges is empty.
func List(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error) {
	var total int64
	for _, v := range vols {
		if v.Size < 0 || total > math.MaxInt64-v.Size {
			return nil, fmt.Errorf("7z: bad size for volume %q: %w", v.Name, archive.ErrFormat)
		}
		total += v.Size
	}
	if total < startHeaderSize {
		return nil, archive.ErrFormat
	}

	start := make([]byte, startHeaderSize)
	if n, err := r.ReadAt(start, 0); n < len(start) {
		return nil, fmt.Errorf("7z: read start header: %w", err)
	}
	if !bytes.Equal(start[:len(signature)], signature) {
		return nil, archive.ErrFormat
	}
	if crc32.ChecksumIEEE(start[12:]) != le.Uint32(start[8:]) {
		return nil, fmt.Errorf("7z: start header CRC mismatch: %w", archive.ErrFormat)
	}
	offset, size := le.Uint64(start[12:]), le.Uint64(start[20:])
	if size == 0 {
		return nil, nil
	}
	room := uint64(total - startHeaderSize)
	if offset > room || size > room-offset || size > maxHeaderSize {
		return nil, fmt.Errorf("7z: header at %d+%d past end: %w", offset, size, archive.ErrFormat)
	}
	header := make([]byte, size)
	if n, err := r.ReadAt(header, startHeaderSize+int64(offset)); n < len(header) {
		return nil, fmt.Errorf("7z: read header: %w", err)
	}
	if crc32.ChecksumIEEE(header) != le.Uint32(start[28:]) {
		return nil, fmt.Errorf("7z: header CRC mismatch: %w", archive.ErrFormat)
	}

	k := keys{password: password, cache: map[string][]byte{}}
	var encrypted bool
	// An encoded header unpacks to another header, which may be encoded again.
	for range 4 {
		if header[0] != idEncodedHeader {
			break
		}
		b := buf{b: header[1:]}
		s := b.readStreams()
		if b.err != nil {
			return nil, b.err
		}
		var err error
		var enc bool
		header, enc, err = decodeHeader(r, total, &s, &k)
		encrypted = encrypted || enc
		if err != nil {
			if encrypted && !errors.Is(err, archive.ErrPassword) {
				return nil, fmt.Errorf("7z: decode encrypted header: %w (%w)", archive.ErrPassword, err)
			}
			return nil, err
		}
		if len(header) == 0 {
			return nil, errCorrupt
		}
	}

	b := buf{b: header}
	if b.u8() != idHeader {
		b.b, b.err = nil, errCorrupt
	}
	id := b.u8()
	if id == idArchiveProperties {
		for b.u8() != 0 {
			b.take(b.number())
		}
		id = b.u8()
	}
	if id == idAdditionalStreamInfo {
		b.readStreams()
		id = b.u8()
	}
	var s streams
	if id == idMainStreamsInfo {
		s = b.readStreams()
		id = b.u8()
	}
	var names []string
	var empty []bool
	if id == idFilesInfo {
		names, empty = b.readFiles()
		id = b.u8()
	}
	if id != idEnd {
		b.b, b.err = nil, errCorrupt
	}
	if b.err != nil {
		if encrypted {
			return nil, fmt.Errorf("7z: decode encrypted header: %w (%w)", archive.ErrPassword, b.err)
		}
		return nil, b.err
	}

	var entries []archive.Entry
	packOff := uint64(startHeaderSize) + s.packPos
	if s.packPos > room {
		return nil, errCorrupt
	}
	var packIdx, subIdx, file int
	for fi, f := range s.folders {
		if len(f.packed) > len(s.packSizes)-packIdx {
			return nil, errCorrupt
		}
		folderStart := packOff
		for _, ps := range s.packSizes[packIdx : packIdx+len(f.packed)] {
			if ps > uint64(total)-packOff {
				return nil, fmt.Errorf("7z: packed data past end: %w", archive.ErrFormat)
			}
			packOff += ps
		}
		packSize := packOff - folderStart
		packIdx += len(f.packed)

		stored := len(f.packed) == 1
		var aesProps []byte
		var encryptedFolder bool
		for _, c := range f.coders {
			switch {
			case c.numIn != 1 || c.numOut != 1:
				stored = false
			case c.method == methodAES:
				stored = stored && !encryptedFolder
				encryptedFolder = true
				aesProps = c.props
			case c.method != methodCopy:
				stored = false
			}
		}
		var key, iv []byte
		if stored && encryptedFolder && password != "" {
			// Unsupported key parameters leave the entries without AES.
			key, iv, _ = k.derive(aesProps)
		}

		var off uint64
		for range s.numSub[fi] {
			size := s.subSizes[subIdx]
			subIdx++
			for file < len(empty) && empty[file] {
				file++
			}
			if file == len(empty) {
				return nil, errCorrupt
			}
			e := archive.Entry{Size: int64(size), Stored: stored, Encrypted: encryptedFolder}
			if names != nil {
				e.Path = names[file]
			}
			file++

			if stored {
				if size > packSize-off {
					return nil, errCorrupt
				}
				length := size
				if encryptedFolder {
					length = min((size+crypto.BlockSize-1)/crypto.BlockSize*crypto.BlockSize, packSize-off)
				}
				e.Ranges = []archive.Range{{Offset: int64(folderStart + off), Length: int64(length)}}
				// A file inside a folder continues the folder's CBC chain, so
				// its IV is the ciphertext block before it.
				if key != nil && off%crypto.BlockSize == 0 {
					fileIV := iv
					if off > 0 {
						fileIV = make([]byte, crypto.BlockSize)
						if n, err := r.ReadAt(fileIV, int64(folderStart+off-crypto.BlockSize)); n < len(fileIV) {
							return nil, fmt.Errorf("7z: read AES IV: %w", err)
						}
					}
					e.AES = &archive.AES{Key: key, IV: fileIV}
				}
			}
			off += size
			if size > 0 {
				entries = append(entries, e)
			}
		}
	}
	if subIdx != len(s.subSizes) || slices.Contains(empty[file:], false) {
		return nil, errCorrupt
	}
	return entries, nil
}

// decodeHeader unpacks the encoded header described by s. It reports whether
// the header was encrypted.
func decodeHeader(r io.ReaderAt, total int64, s *streams, k *keys) (data []byte, encrypted bool, err error) {
	if len(s.folders) != 1 || len(s.packSizes) != 1 || len(s.folders[0].packed) != 1 {
		return nil, false, errors.New("7z: unsupported encoded header layout")
	}
	f := &s.folders[0]
	if slices.ContainsFunc(f.coders, func(c coder) bool { return c.numIn != 1 || c.numOut != 1 }) {
		return nil, false, errors.New("7z: unsupported encoded header coder")
	}
	room := uint64(total - startHeaderSize)
	pos, size := s.packPos, s.packSizes[0]
	if pos > room || size > room-pos || size > maxHeaderSize {
		return nil, false, fmt.Errorf("7z: encoded header past end: %w", archive.ErrFormat)
	}
	if slices.ContainsFunc(f.sizes, func(n uint64) bool { return n > maxHeaderSize }) {
		return nil, false, fmt.Errorf("7z: encoded header too large: %w", archive.ErrFormat)
	}

	// With single-stream coders, coder i owns in stream i and out stream i.
	// Walk from the folder output back to the pack stream.
	chain := make([]int, 0, len(f.coders))
	for c := f.mainOut; len(chain) < len(f.coders); {
		chain = append(chain, c)
		i := slices.IndexFunc(f.bindPairs, func(p bindPair) bool { return p.in == c })
		if i < 0 {
			break
		}
		c = f.bindPairs[i].out
	}
	if chain[len(chain)-1] != f.packed[0] {
		return nil, false, errCorrupt
	}

	data = make([]byte, size)
	if n, err := r.ReadAt(data, startHeaderSize+int64(pos)); n < len(data) {
		return nil, false, fmt.Errorf("7z: read encoded header: %w", err)
	}
	for _, c := range slices.Backward(chain) {
		cd, want := f.coders[c], f.sizes[c]
		switch cd.method {
		case methodCopy:
		case methodAES:
			if k.password == "" {
				return nil, true, fmt.Errorf("7z: header is encrypted: %w", archive.ErrPassword)
			}
			encrypted = true
			key, iv, err := k.derive(cd.props)
			if err != nil {
				return nil, true, err
			}
			if err := crypto.DecryptBlock(data, key, iv); err != nil {
				return nil, true, err
			}
		case methodLZMA:
			if len(cd.props) != 5 {
				return nil, encrypted, errCorrupt
			}
			// The classic .lzma header is the coder properties and the size.
			hdr := le.AppendUint64(slices.Clone(cd.props), want)
			lr, err := lzma.NewReader(io.MultiReader(bytes.NewReader(hdr), bytes.NewReader(data)))
			if err != nil {
				return nil, encrypted, err
			}
			if data, err = io.ReadAll(io.LimitReader(lr, int64(want))); err != nil {
				return nil, encrypted, err
			}
		case methodLZMA2:
			if len(cd.props) != 1 || cd.props[0] > 40 {
				return nil, encrypted, errCorrupt
			}
			p := cd.props[0]
			dict := uint64(2|p&1) << (p/2 + 11)
			if p == 40 {
				dict = math.MaxUint32
			}
			// A dictionary larger than the output is never used.
			dict = max(min(dict, want), lzma.MinDictCap)
			lr, err := lzma.Reader2Config{DictCap: int(dict)}.NewReader2(bytes.NewReader(data))
			if err != nil {
				return nil, encrypted, err
			}
			if data, err = io.ReadAll(io.LimitReader(lr, int64(want))); err != nil {
				return nil, encrypted, err
			}
		default:
			return nil, encrypted, fmt.Errorf("7z: unsupported header method %#x", cd.method)
		}
		if uint64(len(data)) < want {
			return nil, encrypted, errCorrupt
		}
		data = data[:want]
	}
	if f.hasCRC && crc32.ChecksumIEEE(data) != f.crc {
		return nil, encrypted, fmt.Errorf("7z: encoded header CRC mismatch: %w", archive.ErrFormat)
	}
	return data, encrypted, nil
}

// keys derives 7zAES keys. Folders usually share one salt, and each
// derivation hashes 2^cycles times, so keys are cached.
type keys struct {
	password string
	cache    map[string][]byte
}

// derive returns the key and IV of a 7zAES coder from its properties: a byte
// with the cycle count in bits 0-5 and the high bits of the salt and IV
// sizes in bits 7 and 6, a byte with the low bits of the salt size (high
// nibble) and IV size (low nibble), then the salt and the IV.
func (k *keys) derive(props []byte) (key, iv []byte, err error) {
	if len(props) == 0 {
		return nil, nil, errCorrupt
	}
	cycles := props[0] & 0x3f
	if cycles > maxKDFCycles {
		return nil, nil, fmt.Errorf("7z: unsupported AES key cycles %d", cycles)
	}
	var salt, rawIV []byte
	if props[0]&0xc0 != 0 {
		if len(props) < 2 {
			return nil, nil, errCorrupt
		}
		saltLen := int(props[0]>>7) + int(props[1]>>4)
		ivLen := int(props[0]>>6&1) + int(props[1]&0x0f)
		if len(props) < 2+saltLen+ivLen {
			return nil, nil, errCorrupt
		}
		salt = props[2 : 2+saltLen]
		rawIV = props[2+saltLen : 2+saltLen+ivLen]
	}
	iv = make([]byte, crypto.BlockSize)
	copy(iv, rawIV)
	id := string(append([]byte{cycles}, salt...))
	if key = k.cache[id]; key == nil {
		key = crypto.SevenZipKey(k.password, salt, 1<<cycles)
		k.cache[id] = key
	}
	return key, iv, nil
}
