// Package rar lists the files of RAR 4 and RAR 5 archives, including
// multi-volume, encrypted and header-encrypted (RAR 5) ones. It reads only
// headers, never the packed data.
package rar

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"

	"golang.org/x/sync/errgroup"

	"github.com/sirrobot01/decypharr/internal/crypto"
	"github.com/sirrobot01/decypharr/pkg/usenet/archive"
)

const (
	sig4 = "Rar!\x1a\x07\x00"
	sig5 = "Rar!\x1a\x07\x01\x00"

	head5Main  = 1
	head5File  = 2
	head5Crypt = 4
	head5End   = 5

	flag5Extra       = 0x01
	flag5Data        = 0x02
	flag5SplitBefore = 0x08
	flag5SplitAfter  = 0x10

	main5VolNumber   = 0x02
	file5Dir         = 0x01
	file5Time        = 0x02
	file5CRC         = 0x04
	file5SizeUnknown = 0x08
	extra5Crypt      = 0x01
	crypt5PswCheck   = 0x01

	head4Main = 0x73
	head4File = 0x74
	head4End  = 0x7b

	main4FirstVolume = 0x0100
	end4DataCRC      = 0x0002
	end4VolNumber    = 0x0008
	// The end block holds at most the base header, a data CRC, a volume
	// number and 7 reserved bytes.
	maxEnd4 = 7 + 4 + 2 + 7

	flag4LongBlock   = 0x8000
	main4Password    = 0x0080
	file4SplitBefore = 0x0001
	file4SplitAfter  = 0x0002
	file4Encrypted   = 0x0004
	file4DirMask     = 0x00e0
	file4HighSize    = 0x0100
	file4Unicode     = 0x0200
	file4Salt        = 0x0400
	method4Store     = 0x30
	// Some RAR4 writers mark stored data with method 0x81; it streams as is.
	method4Raw = 0x81
	// Files packed by RAR 2.9 and later are encrypted with AES; older ones
	// use ciphers that cannot be streamed.
	unpVer4AES = 29
	salt4Size  = 8

	// The RAR5 format caps a header at 2 MiB, so its size fits a 3-byte vint.
	maxHeader5 = 2 << 20
	readChunk  = 4 << 10
	parallel   = 16
)

var (
	le        = binary.LittleEndian
	errFormat = fmt.Errorf("not a valid RAR archive: %w", archive.ErrFormat)
)

// volume is what one volume's headers say.
type volume struct {
	v5 bool
	// num is the RAR volume number. RAR4 keeps it in the end block, which
	// not every writer fills in; without it num is the index in vols.
	num   int
	parts []part
	// numbered is false when num is only the index in vols.
	numbered bool
}

// part is a file header and the data that follows it in one volume.
type part struct {
	path   string
	off, n int64
	// size is the unpacked size, or -1 when the packed size gives it.
	size                                  int64
	before, after, dir, stored, encrypted bool
	aes                                   *archive.AES
}

type lister struct {
	r        io.ReaderAt
	vols     []archive.Volume
	starts   []int64
	password string

	mu    sync.Mutex
	keys  map[[17]byte]func() *crypto.DerivedKeys
	keys3 map[[salt4Size]byte]func() archive.AES
}

// List returns the files in the RAR archive held by r, whose volumes are vols
// laid end to end. Parts are ordered by the volume number in the volume
// headers: the RAR5 main header, or the RAR4 first-volume flag and end block.
// RAR4 volumes that carry no number keep the order of vols. A missing volume,
// or two different volumes with the same number, is an error.
//
// For a regular release, where one file runs through equal-sized volumes
// whose names number them in order, only the first, second and last volumes
// and a few samples are read; the data ranges of the other volumes follow
// from their sizes. When the names do not give the order, as with obfuscated
// posts, every volume is read.
func List(r io.ReaderAt, vols []archive.Volume, password string) ([]archive.Entry, error) {
	n := len(vols)
	if n == 0 {
		return nil, errFormat
	}
	l := &lister{r: r, vols: vols, starts: make([]int64, n), password: password,
		keys: map[[17]byte]func() *crypto.DerivedKeys{}, keys3: map[[salt4Size]byte]func() archive.AES{}}
	var size int64
	for i, v := range vols {
		if v.Size < 0 || size > math.MaxInt64-v.Size {
			return nil, fmt.Errorf("rar: bad size for volume %q: %w", v.Name, archive.ErrFormat)
		}
		l.starts[i] = size
		size += v.Size
	}

	vs := make([]*volume, n)
	picks := []int{0, 1, n - 1}
	if n <= 5 {
		picks = []int{0, 1, 2, 3, 4}[:n]
	} else if !namesInOrder(vols) {
		// Without names to go by, a volume that is not read could sit
		// anywhere in the set.
		picks = make([]int, n)
		for i := range picks {
			picks[i] = i
		}
	} else {
		// The RAR5 volume number grows to two bytes at 128 and to three at
		// 16384, which can move the data start. Those volumes serve as the
		// template for the volumes after them.
		m := n - 3
		picks = append(picks, 2+m/3, 2+2*m/3)
		for _, b := range []int{128, 16384} {
			if b < n-1 {
				picks = append(picks, b)
			}
		}
		slices.Sort(picks)
		picks = slices.Compact(picks)
	}
	if err := l.parse(vs, picks); err != nil {
		return nil, err
	}
	if !l.infer(vs) {
		rest := make([]int, 0, n)
		for i, v := range vs {
			if v == nil {
				rest = append(rest, i)
			}
		}
		if err := l.parse(vs, rest); err != nil {
			return nil, err
		}
	}
	return l.merge(vs)
}

func (l *lister) parse(vs []*volume, idx []int) error {
	var g errgroup.Group
	g.SetLimit(parallel)
	for _, i := range idx {
		if vs[i] != nil {
			continue
		}
		g.Go(func() error {
			c := cursor{r: l.r, base: l.starts[i], size: l.vols[i].Size}
			sig, err := c.bytes(0, len(sig5))
			switch {
			case err != nil:
			case string(sig) == sig5:
				vs[i], err = l.volume5(&c)
			case string(sig[:len(sig4)]) == sig4:
				vs[i], err = l.volume4(&c)
				if err == nil && !vs[i].numbered {
					vs[i].num = i
				}
			default:
				err = errFormat
			}
			if err != nil {
				return fmt.Errorf("rar: volume %q: %w", l.vols[i].Name, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// infer fills in the volumes that were not parsed when the parsed ones show a
// single file running through equal-sized volumes with the same header
// layout. It reports false, changing nothing, when that does not hold.
func (l *lister) infer(vs []*volume) bool {
	n := len(vs)
	if !slices.Contains(vs, nil) {
		return true
	}
	first, second, last := vs[0], vs[1], vs[n-1]
	if len(first.parts) == 0 || len(second.parts) != 1 || len(last.parts) == 0 {
		return false
	}
	head, tail, ref := first.parts[len(first.parts)-1], last.parts[0], second.parts[0]
	if !ref.before || !ref.after || !head.after || head.path != ref.path || !tail.before || tail.path != ref.path {
		return false
	}
	for i, v := range vs {
		if v != nil && (v.v5 != first.v5 || v.num != i) {
			return false
		}
	}

	pred := make([]part, n)
	refStart := l.starts[1]
	for i := 2; i < n-1; i++ {
		if l.vols[i].Size != l.vols[1].Size {
			return false
		}
		want := ref
		want.off += l.starts[i] - refStart
		v := vs[i]
		if v == nil {
			pred[i] = want
			continue
		}
		if len(v.parts) != 1 {
			return false
		}
		got := v.parts[0]
		// Only the first part of an entry gives its AES key and IV.
		got.aes = want.aes
		if (i == 128 || i == 16384) && got.off+got.n == want.off+want.n {
			want.off, want.n = got.off, got.n
			ref, refStart = got, l.starts[i]
		}
		if got != want {
			return false
		}
	}
	for i, v := range vs {
		if v == nil {
			vs[i] = &volume{v5: first.v5, num: i, parts: []part{pred[i]}}
		}
	}
	return true
}

func (l *lister) merge(vs []*volume) ([]archive.Entry, error) {
	order := make([]int, len(vs))
	for i, v := range vs {
		if v.v5 != vs[0].v5 {
			return nil, fmt.Errorf("rar: volumes mix RAR4 and RAR5: %w", archive.ErrFormat)
		}
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Compare(vs[a].num, vs[b].num)
	})
	order, err := l.checkOrder(vs, order)
	if err != nil {
		return nil, err
	}

	var entries []archive.Entry
	open := map[string]int{}
	for _, i := range order {
		for _, p := range vs[i].parts {
			if p.dir {
				continue
			}
			rg := archive.Range{Offset: p.off, Length: p.n}
			if p.before {
				// A continuation without its first part cannot be streamed.
				if j, ok := open[p.path]; ok {
					entries[j].Ranges = append(entries[j].Ranges, rg)
				}
				continue
			}
			open[p.path] = len(entries)
			entries = append(entries, archive.Entry{
				Path:      p.path,
				Size:      p.size,
				Ranges:    []archive.Range{rg},
				Stored:    p.stored,
				Encrypted: p.encrypted,
				AES:       p.aes,
			})
		}
	}
	for i := range entries {
		if e := &entries[i]; e.Size < 0 {
			e.Size = 0
			for _, rg := range e.Ranges {
				e.Size += rg.Length
			}
		}
	}
	return entries, nil
}

func (l *lister) volume5(c *cursor) (*volume, error) {
	// A main header without a volume number belongs to the first volume.
	v := &volume{v5: true, numbered: true}
	var key, plain []byte
	for pos := int64(len(sig5)); pos < c.size; {
		var body []byte
		var end int64
		if key == nil {
			b, err := c.bytes(pos, 7)
			if err != nil {
				return nil, err
			}
			size, k := binary.Uvarint(b[4:7])
			if k <= 0 || size > maxHeader5 {
				return nil, errFormat
			}
			total := 4 + k + int(size)
			h, err := c.bytes(pos, total)
			if err != nil {
				return nil, err
			}
			if crc32.ChecksumIEEE(h[4:]) != le.Uint32(h) {
				return nil, fmt.Errorf("header CRC mismatch at %d: %w", pos, archive.ErrFormat)
			}
			body, end = h[4+k:], pos+int64(total)
		} else {
			// An encrypted header is a 16-byte IV followed by the header,
			// padded to the AES block size.
			b, err := c.bytes(pos, 32)
			if err != nil {
				return nil, err
			}
			plain = append(plain[:0], b[16:32]...)
			if err := crypto.DecryptBlock(plain, key, b[:16]); err != nil {
				return nil, err
			}
			size, k := binary.Uvarint(plain[4:7])
			if k <= 0 || size > maxHeader5 {
				return nil, archive.ErrPassword
			}
			total := 4 + k + int(size)
			padded := (total + crypto.BlockSize - 1) &^ (crypto.BlockSize - 1)
			h, err := c.bytes(pos, 16+padded)
			if err != nil {
				return nil, err
			}
			plain = append(plain[:0], h[16:]...)
			if err := crypto.DecryptBlock(plain, key, h[:16]); err != nil {
				return nil, err
			}
			if crc32.ChecksumIEEE(plain[4:total]) != le.Uint32(plain) {
				return nil, archive.ErrPassword
			}
			body, end = plain[4+k:total], pos+16+int64(padded)
		}

		f := fields{b: body}
		typ, flags := f.uvarint(), f.uvarint()
		var extra, data uint64
		if flags&flag5Extra != 0 {
			extra = f.uvarint()
		}
		if flags&flag5Data != 0 {
			data = f.uvarint()
		}
		if f.bad || extra > uint64(len(f.b)) {
			return nil, errFormat
		}
		ext := f.b[uint64(len(f.b))-extra:]
		f.b = f.b[:uint64(len(f.b))-extra]
		n := int64(min(data, uint64(c.size-end)))

		switch typ {
		case head5Crypt:
			h, err := crypto.ParseEncryptionHeader(f.b)
			if err != nil || h.Version != 0 || h.KdfCount > crypto.MaxKdfCount {
				return nil, errFormat
			}
			if l.password == "" {
				return nil, fmt.Errorf("headers are encrypted: %w", archive.ErrPassword)
			}
			keys := l.derive(h.Salt, byte(h.KdfCount))
			if h.HasPwCheck && !crypto.VerifyPassword(keys, h.PwCheck) {
				return nil, archive.ErrPassword
			}
			key = keys.Key
		case head5Main:
			if f.uvarint()&main5VolNumber != 0 {
				num := f.uvarint()
				if num > math.MaxInt32 {
					return nil, errFormat
				}
				v.num = int(num)
			}
			if f.bad {
				return nil, errFormat
			}
		case head5File:
			fflags, size, _ := f.uvarint(), f.uvarint(), f.uvarint()
			if fflags&file5Time != 0 {
				f.next(4)
			}
			if fflags&file5CRC != 0 {
				f.next(4)
			}
			comp, _ := f.uvarint(), f.uvarint()
			name := f.next(f.uvarint())
			if f.bad || size > math.MaxInt64 {
				return nil, errFormat
			}
			p := part{
				path:   strings.ToValidUTF8(string(name), "�"),
				off:    c.base + end,
				n:      n,
				size:   int64(size),
				before: flags&flag5SplitBefore != 0,
				after:  flags&flag5SplitAfter != 0,
				dir:    fflags&file5Dir != 0,
				// Compression info bits 7-9 hold the method; 0 is store.
				stored: comp>>7&7 == 0,
			}
			if fflags&file5SizeUnknown != 0 {
				p.size = -1
			}
			for e := (fields{b: ext}); len(e.b) > 0; {
				rec := fields{b: e.next(e.uvarint())}
				if e.bad {
					return nil, errFormat
				}
				if rec.uvarint() != extra5Crypt {
					continue
				}
				ver, cflags := rec.uvarint(), rec.uvarint()
				kdf, salt, iv := rec.next(1), rec.next(16), rec.next(16)
				var check []byte
				if cflags&crypt5PswCheck != 0 {
					check = rec.next(12)
				}
				if rec.bad || ver != 0 || kdf[0] > crypto.MaxKdfCount {
					return nil, errFormat
				}
				p.encrypted = true
				if l.password == "" {
					continue
				}
				keys := l.derive(salt, kdf[0])
				// The record's check holds 8 bytes of the key hash and a
				// 4-byte checksum of them, as does PwCheck.
				if check != nil && !crypto.VerifyPassword(keys, check) {
					return nil, archive.ErrPassword
				}
				p.aes = &archive.AES{Key: keys.Key, IV: bytes.Clone(iv)}
			}
			v.parts = append(v.parts, p)
			// A file that continues in the next volume is the last one here.
			if p.after {
				return v, nil
			}
		case head5End:
			return v, nil
		}
		if int64(data) != n {
			break
		}
		pos = end + n
	}
	return v, nil
}

func (l *lister) volume4(c *cursor) (*volume, error) {
	v := &volume{}
	// With encrypted headers every header after the main one is an 8-byte
	// salt and the header, AES-CBC encrypted and padded to the block size.
	var encrypted bool
	defer func() {
		if !v.numbered && !encrypted {
			v.num, v.numbered = endVolume4(c)
		}
	}()
	for pos := int64(len(sig4)); pos+7 <= c.size; {
		var h []byte
		var end int64
		if !encrypted {
			b, err := c.bytes(pos, 7)
			if err != nil {
				return nil, err
			}
			hsize := int(le.Uint16(b[5:]))
			if hsize < 7 {
				return nil, errFormat
			}
			if h, err = c.bytes(pos, hsize); err != nil {
				return nil, err
			}
			end = pos + int64(hsize)
		} else {
			b, err := c.bytes(pos, salt4Size+crypto.BlockSize)
			if err != nil {
				return nil, err
			}
			aes := l.derive3([salt4Size]byte(b))
			first := slices.Clone(b[salt4Size:])
			if err := crypto.DecryptBlock(first, aes.Key, aes.IV); err != nil {
				return nil, err
			}
			hsize := int(le.Uint16(first[5:]))
			padded := (hsize + crypto.BlockSize - 1) &^ (crypto.BlockSize - 1)
			// A wrong key decrypts to a random size.
			if hsize < 7 || pos+salt4Size+int64(padded) > c.size {
				return nil, archive.ErrPassword
			}
			b, err = c.bytes(pos+salt4Size, padded)
			if err != nil {
				return nil, err
			}
			h = slices.Clone(b)
			if err := crypto.DecryptBlock(h, aes.Key, aes.IV); err != nil {
				return nil, err
			}
			h = h[:hsize]
			end = pos + salt4Size + int64(padded)
		}
		typ, flags, hsize := h[2], le.Uint16(h[3:]), len(h)
		var data uint64
		if flags&flag4LongBlock != 0 {
			if hsize < 11 {
				return nil, errFormat
			}
			data = uint64(le.Uint32(h[7:]))
		}

		if (encrypted || typ == head4Main || typ == head4File) && uint16(crc32.ChecksumIEEE(h[2:])) != le.Uint16(h) {
			if encrypted {
				return nil, archive.ErrPassword
			}
			return nil, fmt.Errorf("header CRC mismatch at %d: %w", pos, archive.ErrFormat)
		}

		switch typ {
		case head4End:
			return v, nil
		case head4Main:
			if flags&main4FirstVolume != 0 {
				v.num, v.numbered = 0, true
			}
			if flags&main4Password != 0 {
				if l.password == "" {
					return nil, fmt.Errorf("headers are encrypted: %w", archive.ErrPassword)
				}
				encrypted = true
			}
		case head4File:
			// The fixed part ends with the attributes at 28; with HIGH_SIZE the
			// high words of the packed and unpacked sizes follow.
			nameAt := 32
			if flags&file4HighSize != 0 {
				nameAt = 40
			}
			if hsize < nameAt {
				return nil, errFormat
			}
			size := uint64(le.Uint32(h[11:]))
			if nameAt == 40 {
				data |= uint64(le.Uint32(h[32:])) << 32
				size |= uint64(le.Uint32(h[36:])) << 32
			}
			nameLen := int(le.Uint16(h[26:]))
			if nameAt+nameLen > hsize || size > math.MaxInt64 {
				return nil, errFormat
			}
			raw := h[nameAt : nameAt+nameLen]
			name := string(raw)
			if i := bytes.IndexByte(raw, 0); flags&file4Unicode != 0 && i >= 0 {
				name = unicodeName(raw[:i], raw[i+1:])
			}
			method := h[25]
			p := part{
				path:      strings.ReplaceAll(strings.ToValidUTF8(name, "�"), `\`, "/"),
				off:       c.base + end,
				n:         int64(min(data, uint64(c.size-end))),
				size:      int64(size),
				before:    flags&file4SplitBefore != 0,
				after:     flags&file4SplitAfter != 0,
				dir:       flags&file4DirMask == file4DirMask,
				stored:    method == method4Store || method == method4Raw,
				encrypted: flags&file4Encrypted != 0,
			}
			if method == method4Raw {
				p.size = -1
			}
			// The salt follows the name. The cipher runs on through the
			// parts in later volumes, so only the first part's key matters.
			saltAt := nameAt + nameLen
			if p.encrypted && !p.before && l.password != "" && h[24] >= unpVer4AES && flags&file4Salt != 0 && saltAt+salt4Size <= hsize {
				aes := l.derive3([salt4Size]byte(h[saltAt:]))
				p.aes = &aes
			}
			v.parts = append(v.parts, p)
			if p.after {
				return v, nil
			}
		}
		if data > uint64(c.size-end) {
			break
		}
		pos = end + int64(data)
	}
	return v, nil
}

// unicodeName decodes a RAR4 Unicode file name: the ASCII name, then a
// compressed UTF-16 form that copies or patches the ASCII bytes.
func unicodeName(ascii, enc []byte) string {
	if len(enc) == 0 {
		return string(ascii)
	}
	high := uint16(enc[0])
	enc = enc[1:]
	var out []uint16
	var flags byte
	for bits := 0; len(enc) > 0; bits -= 2 {
		if bits == 0 {
			flags, enc, bits = enc[0], enc[1:], 8
			if len(enc) == 0 {
				break
			}
		}
		switch flags >> 6 {
		case 0:
			out, enc = append(out, uint16(enc[0])), enc[1:]
		case 1:
			out, enc = append(out, uint16(enc[0])|high<<8), enc[1:]
		case 2:
			if len(enc) < 2 {
				return string(ascii)
			}
			out, enc = append(out, le.Uint16(enc)), enc[2:]
		case 3:
			n := enc[0]
			enc = enc[1:]
			if n&0x80 == 0 {
				for range int(n) + 2 {
					if len(out) >= len(ascii) {
						break
					}
					out = append(out, uint16(ascii[len(out)]))
				}
				break
			}
			if len(enc) == 0 {
				return string(ascii)
			}
			fix := enc[0]
			enc = enc[1:]
			for range int(n&0x7f) + 2 {
				if len(out) >= len(ascii) {
					break
				}
				out = append(out, uint16(ascii[len(out)]+fix)|high<<8)
			}
		}
		flags <<= 2
	}
	return string(utf16.Decode(out))
}

// derive returns the RAR5 keys for a salt and KDF count. Every volume repeats
// the same salts, and a derivation runs 2^count HMAC rounds, so each is done
// once.
func (l *lister) derive(salt []byte, kdf byte) *crypto.DerivedKeys {
	var k [17]byte
	copy(k[:], salt)
	k[16] = kdf
	l.mu.Lock()
	f, ok := l.keys[k]
	if !ok {
		f = sync.OnceValue(func() *crypto.DerivedKeys {
			return crypto.DeriveKeys([]byte(l.password), k[:16], int(kdf))
		})
		l.keys[k] = f
	}
	l.mu.Unlock()
	return f()
}

// derive3 returns the RAR 2.9 to 4.x AES key and IV for a salt. Volumes and
// encrypted headers repeat the same salt, and a derivation runs 2^18 SHA-1
// rounds, so each is done once.
func (l *lister) derive3(salt [salt4Size]byte) archive.AES {
	l.mu.Lock()
	f, ok := l.keys3[salt]
	if !ok {
		f = sync.OnceValue(func() archive.AES {
			key, iv := crypto.RAR3Key(l.password, salt[:])
			return archive.AES{Key: key, IV: iv}
		})
		l.keys3[salt] = f
	}
	l.mu.Unlock()
	return f()
}

// cursor reads the headers of one volume. Each read fetches at least
// readChunk bytes, so headers that follow each other come from one read.
type cursor struct {
	r          io.ReaderAt
	base, size int64
	buf        []byte
	at         int64
}

// bytes returns n bytes at volume offset off. They stay valid until the next
// call.
func (c *cursor) bytes(off int64, n int) ([]byte, error) {
	if off >= c.at && off+int64(n) <= c.at+int64(len(c.buf)) {
		return c.buf[off-c.at:][:n], nil
	}
	if off < 0 || int64(n) > c.size-off {
		return nil, fmt.Errorf("header at %d runs past the volume end: %w", off, archive.ErrFormat)
	}
	m := int(max(int64(n), min(readChunk, c.size-off)))
	c.buf = slices.Grow(c.buf[:0], m)[:m]
	if k, err := c.r.ReadAt(c.buf, c.base+off); k < m {
		c.buf = c.buf[:0]
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read at %d: %w", c.base+off, err)
	}
	c.at = off
	return c.buf[:n], nil
}

// fields decodes RAR5 header fields. A read past the end sets bad, and all
// later reads return zero values.
type fields struct {
	b   []byte
	bad bool
}

func (f *fields) uvarint() uint64 {
	v, n := binary.Uvarint(f.b)
	if n <= 0 {
		f.b, f.bad = nil, true
		return 0
	}
	f.b = f.b[n:]
	return v
}

func (f *fields) next(n uint64) []byte {
	if n > uint64(len(f.b)) {
		f.b, f.bad = nil, true
		return nil
	}
	b := f.b[:n]
	f.b = f.b[n:]
	return b
}

// endVolume4 reads the volume number from the end block that closes a RAR4
// volume, when the writer stored one.
func endVolume4(c *cursor) (int, bool) {
	n := int64(min(maxEnd4+8, c.size))
	b, err := c.bytes(c.size-n, int(n))
	if err != nil {
		return 0, false
	}
	b = slices.Clone(b)
	for i := len(b) - 7; i >= 0; i-- {
		size := int(le.Uint16(b[i+5:]))
		if b[i+2] != head4End || size < 7 || i+size > len(b) {
			continue
		}
		h := b[i : i+size]
		if uint16(crc32.ChecksumIEEE(h[2:])) != le.Uint16(h) {
			continue
		}
		flags := le.Uint16(h[3:])
		at := 7
		if flags&end4DataCRC != 0 {
			at += 4
		}
		if flags&end4VolNumber == 0 || at+2 > size {
			return 0, false
		}
		return int(le.Uint16(h[at:])), true
	}
	return 0, false
}

// checkOrder drops repeated copies of a volume from order, which is sorted by
// volume number, and fails when the numbers have a gap or two different
// volumes share a number.
func (l *lister) checkOrder(vs []*volume, order []int) ([]int, error) {
	kept := order[:0:0]
	for _, i := range order {
		if len(kept) > 0 {
			j := kept[len(kept)-1]
			if vs[j].num == vs[i].num {
				same, err := l.sameVolume(j, i)
				if err != nil {
					return nil, err
				}
				if !same {
					return nil, fmt.Errorf("rar: volumes %q and %q are both volume %d but differ: %w",
						l.vols[j].Name, l.vols[i].Name, vs[i].num, archive.ErrFormat)
				}
				continue
			}
		}
		kept = append(kept, i)
	}
	for k, i := range kept {
		if vs[i].num != k {
			return nil, fmt.Errorf("rar: volume %d is missing: %w", k, archive.ErrFormat)
		}
	}
	return kept, nil
}

// sameVolume reports whether volumes a and b look like two posts of the same
// volume: the same size, the same leading bytes and the same trailing bytes.
func (l *lister) sameVolume(a, b int) (bool, error) {
	if l.vols[a].Size != l.vols[b].Size {
		return false, nil
	}
	size := l.vols[a].Size
	head := min(size, 64<<10)
	tail := min(size-head, 4<<10)
	for _, rg := range [][2]int64{{0, head}, {size - tail, tail}} {
		x, y := make([]byte, rg[1]), make([]byte, rg[1])
		if _, err := l.r.ReadAt(x, l.starts[a]+rg[0]); err != nil && err != io.EOF {
			return false, err
		}
		if _, err := l.r.ReadAt(y, l.starts[b]+rg[0]); err != nil && err != io.EOF {
			return false, err
		}
		if !bytes.Equal(x, y) {
			return false, nil
		}
	}
	return true, nil
}

var (
	partName = regexp.MustCompile(`(?i)\.part0*(\d+)\.rar$`)
	oldName  = regexp.MustCompile(`(?i)\.(rar|[r-z]\d\d)$`)
)

// namesInOrder reports whether every volume name gives a volume number and
// the names count up from the first volume in the order of vols.
func namesInOrder(vols []archive.Volume) bool {
	for i, v := range vols {
		n, ok := nameVolume(v.Name)
		if !ok || n != i {
			return false
		}
	}
	return true
}

// nameVolume returns the volume number a RAR volume name gives: name.partN.rar
// is volume N-1; name.rar is volume 0, then name.r00 to name.r99, name.s00
// and on.
func nameVolume(name string) (int, bool) {
	if m := partName.FindStringSubmatch(name); m != nil {
		n, err := strconv.Atoi(m[1])
		return n - 1, err == nil && n > 0
	}
	m := oldName.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	ext := strings.ToLower(m[1])
	if ext == "rar" {
		return 0, true
	}
	n, _ := strconv.Atoi(ext[1:])
	return 1 + int(ext[0]-'r')*100 + n, true
}
