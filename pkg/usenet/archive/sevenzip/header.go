package sevenzip

import (
	"math"
	"slices"
	"unicode/utf16"
)

// Property IDs of the 7z header (DOC/7zFormat.txt).
const (
	idEnd                  = 0x00
	idHeader               = 0x01
	idArchiveProperties    = 0x02
	idAdditionalStreamInfo = 0x03
	idMainStreamsInfo      = 0x04
	idFilesInfo            = 0x05
	idPackInfo             = 0x06
	idUnpackInfo           = 0x07
	idSubStreamsInfo       = 0x08
	idSize                 = 0x09
	idCRC                  = 0x0a
	idFolder               = 0x0b
	idCodersUnpackSize     = 0x0c
	idNumUnpackStream      = 0x0d
	idEmptyStream          = 0x0e
	idName                 = 0x11
	idEncodedHeader        = 0x17
)

// 7-Zip refuses folders with more coders or coder streams than this.
const maxFolderStreams = 64

type coder struct {
	method        uint64
	numIn, numOut int
	props         []byte
}

// bindPair feeds the out stream out of one coder into the in stream in of
// another. Stream indices count across all coders of the folder.
type bindPair struct{ in, out int }

type folder struct {
	coders    []coder
	bindPairs []bindPair
	// packed holds the in streams that read pack streams, in pack order.
	packed []int
	// sizes holds the unpacked size of every out stream.
	sizes   []uint64
	mainOut int
	size    uint64
	crc     uint32
	hasCRC  bool
}

type streams struct {
	packPos   uint64
	packSizes []uint64
	folders   []folder
	// numSub holds the number of files in each folder. subSizes holds their
	// sizes, folder after folder.
	numSub   []int
	subSizes []uint64
}

// buf reads header values. The first malformed read sets err and empties
// the buffer, so later reads return zero values.
type buf struct {
	b   []byte
	err error
}

func (b *buf) take(n uint64) []byte {
	if n > uint64(len(b.b)) {
		b.b, b.err = nil, errCorrupt
		return nil
	}
	p := b.b[:n]
	b.b = b.b[n:]
	return p
}

func (b *buf) u8() byte {
	if len(b.b) == 0 {
		b.b, b.err = nil, errCorrupt
		return 0
	}
	c := b.b[0]
	b.b = b.b[1:]
	return c
}

// number reads a 7z UINT64: the count of leading one bits of the first byte
// is the count of little-endian bytes that follow, and the rest of the first
// byte holds the high bits.
func (b *buf) number() uint64 {
	first := b.u8()
	var v uint64
	for i := range 8 {
		mask := byte(0x80) >> i
		if first&mask == 0 {
			return v | uint64(first&(mask-1))<<(8*i)
		}
		v |= uint64(b.u8()) << (8 * i)
	}
	return v
}

// count reads a number of items. Every item takes at least one header byte,
// so a count above the bytes left is corrupt.
func (b *buf) count() int {
	n := b.number()
	if n > uint64(len(b.b)) {
		b.b, b.err = nil, errCorrupt
		return 0
	}
	return int(n)
}

// bits reads a bit vector of n items, most significant bit first.
func (b *buf) bits(n int) []bool {
	p := b.take(uint64(n+7) / 8)
	if p == nil {
		return nil
	}
	v := make([]bool, n)
	for i := range v {
		v[i] = p[i/8]&(0x80>>(i%8)) != 0
	}
	return v
}

func (b *buf) digests(n int) (defined []bool, crcs []uint32) {
	if b.u8() == 0 {
		defined = b.bits(n)
	} else {
		defined = make([]bool, n)
		for i := range defined {
			defined[i] = true
		}
	}
	crcs = make([]uint32, len(defined))
	for i, ok := range defined {
		if !ok {
			continue
		}
		if p := b.take(4); p != nil {
			crcs[i] = le.Uint32(p)
		}
	}
	return defined, crcs
}

func (b *buf) readStreams() streams {
	var s streams
	id := b.u8()
	if id == idPackInfo {
		s.packPos = b.number()
		s.packSizes = make([]uint64, b.count())
		for id = b.u8(); id != idEnd; id = b.u8() {
			switch id {
			case idSize:
				for i := range s.packSizes {
					s.packSizes[i] = b.number()
				}
			case idCRC:
				b.digests(len(s.packSizes))
			default:
				b.b, b.err = nil, errCorrupt
			}
		}
		id = b.u8()
	}

	if id == idUnpackInfo {
		if b.u8() != idFolder {
			b.b, b.err = nil, errCorrupt
		}
		s.folders = make([]folder, b.count())
		if b.u8() != 0 {
			// The folders live in another stream; 7-Zip never writes this.
			b.b, b.err = nil, errCorrupt
		}
		for i := range s.folders {
			s.folders[i] = b.readFolder()
		}
		if b.u8() != idCodersUnpackSize || b.err != nil {
			b.b, b.err = nil, errCorrupt
			return s
		}
		for i := range s.folders {
			f := &s.folders[i]
			for j := range f.sizes {
				if f.sizes[j] = b.number(); f.sizes[j] > math.MaxInt64 {
					b.b, b.err = nil, errCorrupt
				}
			}
			f.size = f.sizes[f.mainOut]
		}
		for id = b.u8(); id != idEnd; id = b.u8() {
			if id != idCRC {
				b.b, b.err = nil, errCorrupt
				break
			}
			defined, crcs := b.digests(len(s.folders))
			for i := range defined {
				s.folders[i].hasCRC, s.folders[i].crc = defined[i], crcs[i]
			}
		}
		id = b.u8()
	}

	s.numSub = make([]int, len(s.folders))
	for i := range s.numSub {
		s.numSub[i] = 1
	}
	if id != idSubStreamsInfo {
		for _, f := range s.folders {
			s.subSizes = append(s.subSizes, f.size)
		}
	} else {
		id = b.u8()
		if id == idNumUnpackStream {
			var sizes int
			for i := range s.numSub {
				s.numSub[i] = b.count()
				sizes += max(s.numSub[i]-1, 0)
			}
			// Every file but the last of each folder has its size written.
			if sizes > len(b.b) {
				b.b, b.err = nil, errCorrupt
				return s
			}
			id = b.u8()
		}
		for i, n := range s.numSub {
			if n == 0 {
				continue
			}
			if n > 1 && id != idSize {
				b.b, b.err = nil, errCorrupt
				return s
			}
			size := s.folders[i].size
			for range n - 1 {
				v := b.number()
				if v > size {
					b.b, b.err = nil, errCorrupt
					return s
				}
				s.subSizes = append(s.subSizes, v)
				size -= v
			}
			s.subSizes = append(s.subSizes, size)
		}
		if id == idSize {
			id = b.u8()
		}
		for ; id != idEnd; id = b.u8() {
			if id != idCRC {
				b.b, b.err = nil, errCorrupt
				break
			}
			// Folders with one file and a folder CRC have no file CRC.
			var n int
			for i, k := range s.numSub {
				if k != 1 || !s.folders[i].hasCRC {
					n += k
				}
			}
			b.digests(n)
		}
		id = b.u8()
	}
	if id != idEnd {
		b.b, b.err = nil, errCorrupt
	}
	return s
}

func (b *buf) readFolder() folder {
	var f folder
	n := b.count()
	if n == 0 || n > maxFolderStreams {
		b.b, b.err = nil, errCorrupt
		return f
	}
	f.coders = make([]coder, n)
	var numIn, numOut int
	for i := range f.coders {
		c := &f.coders[i]
		flags := b.u8()
		// Bit 7 marks alternative methods, which 7-Zip never supported.
		if flags&0x80 != 0 || flags&0x0f > 8 {
			b.b, b.err = nil, errCorrupt
			return f
		}
		for _, x := range b.take(uint64(flags & 0x0f)) {
			c.method = c.method<<8 | uint64(x)
		}
		c.numIn, c.numOut = 1, 1
		if flags&0x10 != 0 {
			c.numIn, c.numOut = b.count(), b.count()
		}
		if flags&0x20 != 0 {
			c.props = b.take(b.number())
		}
		numIn += c.numIn
		numOut += c.numOut
		if numIn > maxFolderStreams || numOut > maxFolderStreams {
			b.b, b.err = nil, errCorrupt
			return f
		}
	}
	if numOut == 0 || b.err != nil {
		b.b, b.err = nil, errCorrupt
		return f
	}

	f.bindPairs = make([]bindPair, numOut-1)
	for i := range f.bindPairs {
		p := bindPair{int(min(b.number(), maxFolderStreams)), int(min(b.number(), maxFolderStreams))}
		if p.in >= numIn || p.out >= numOut || slices.ContainsFunc(f.bindPairs[:i], func(q bindPair) bool {
			return q.in == p.in || q.out == p.out
		}) {
			b.b, b.err = nil, errCorrupt
			return f
		}
		f.bindPairs[i] = p
	}

	numPacked := numIn - len(f.bindPairs)
	if numPacked < 1 {
		b.b, b.err = nil, errCorrupt
		return f
	}
	if numPacked == 1 {
		for in := range numIn {
			if !slices.ContainsFunc(f.bindPairs, func(p bindPair) bool { return p.in == in }) {
				f.packed = []int{in}
				break
			}
		}
	} else {
		f.packed = make([]int, numPacked)
		for i := range f.packed {
			if f.packed[i] = int(min(b.number(), maxFolderStreams)); f.packed[i] >= numIn {
				b.b, b.err = nil, errCorrupt
				return f
			}
		}
	}

	f.mainOut = -1
	for out := range numOut {
		if !slices.ContainsFunc(f.bindPairs, func(p bindPair) bool { return p.out == out }) {
			f.mainOut = out
			break
		}
	}
	f.sizes = make([]uint64, numOut)
	return f
}

// readFiles returns the file names and, for each file, whether it has no
// data stream (a directory or an empty file).
func (b *buf) readFiles() (names []string, empty []bool) {
	n := b.count()
	empty = make([]bool, n)
	for {
		typ := b.number()
		if typ == idEnd {
			return names, empty
		}
		p := buf{b: b.take(b.number())}
		switch typ {
		case idEmptyStream:
			empty = p.bits(n)
		case idName:
			if p.u8() != 0 {
				// Names stored in another stream; 7-Zip never writes this.
				b.b, b.err = nil, errCorrupt
				return nil, nil
			}
			names = make([]string, 0, n)
			var u []uint16
			for range n {
				u = u[:0]
				for {
					c := p.take(2)
					if c == nil {
						b.b, b.err = nil, errCorrupt
						return nil, nil
					}
					if c[0] == 0 && c[1] == 0 {
						break
					}
					u = append(u, le.Uint16(c))
				}
				names = append(names, string(utf16.Decode(u)))
			}
		}
		if p.err != nil {
			b.b, b.err = nil, errCorrupt
			return nil, nil
		}
	}
}
