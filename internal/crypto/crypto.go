// Package crypto derives the AES keys of RAR and 7z archives and decrypts
// their AES-CBC data.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math/bits"
	"slices"
	"unicode/utf16"
)

const (
	// BlockSize AES block size
	BlockSize = 16

	// MaxPbkdf2Salt RAR5 constants
	MaxPbkdf2Salt = 64
	PwCheckSize   = 8
	MaxKdfCount   = 24
)

var (
	ErrBadPassword   = errors.New("rar: incorrect password")
	ErrInvalidIVSize = errors.New("rar: invalid IV size")
	ErrInvalidData   = errors.New("rar: invalid encrypted data")
)

// DerivedKeys contains the keys derived from a password using RAR5's PBKDF2.
type DerivedKeys struct {
	Key      []byte // AES-256 key for decryption (32 bytes)
	CheckKey []byte // Key for checksum verification (32 bytes)
	PwCheck  []byte // Password verification value (12 bytes)
}

// DeriveKeys derives encryption keys from password using RAR5's PBKDF2-HMAC-SHA256.
// kdfCount is the log2 of iterations (actual iterations = 2^kdfCount).
// This implementation matches RAR5's calcKeys50 algorithm.
func DeriveKeys(password, salt []byte, kdfCount int) *DerivedKeys {
	if len(salt) > MaxPbkdf2Salt {
		salt = salt[:MaxPbkdf2Salt]
	}

	// Calculate actual iteration count
	iterations := 1 << uint(kdfCount)

	// Initialize HMAC with password
	prf := hmac.New(sha256.New, password)
	prf.Write(salt)
	prf.Write([]byte{0, 0, 0, 1}) // Counter = 1

	// Initial values
	t := prf.Sum(nil)
	u := make([]byte, len(t))
	copy(u, t)

	iterations--

	// Derive 3 keys with different iteration counts
	keys := make([][]byte, 3)
	iterCounts := []int{iterations, 16, 16}

	for i, iter := range iterCounts {
		for iter > 0 {
			prf.Reset()
			prf.Write(u)
			u = prf.Sum(u[:0])
			for j := range u {
				t[j] ^= u[j]
			}
			iter--
		}
		keys[i] = make([]byte, len(t))
		copy(keys[i], t)
	}

	// Build password check value
	pwcheck := make([]byte, len(keys[2]))
	copy(pwcheck, keys[2])

	// XOR fold the password check
	for i, v := range pwcheck[PwCheckSize:] {
		pwcheck[i&(PwCheckSize-1)] ^= v
	}
	pwcheck = pwcheck[:PwCheckSize]

	// Add SHA256 checksum (first 4 bytes)
	sum := sha256.Sum256(pwcheck)
	pwcheck = append(pwcheck, sum[:4]...)

	return &DerivedKeys{
		Key:      keys[0],
		CheckKey: keys[1],
		PwCheck:  pwcheck,
	}
}

// VerifyPassword checks if the password is correct by comparing password check values.
// expectedCheck is the 12-byte value stored in the encryption header.
func VerifyPassword(keys *DerivedKeys, expectedCheck []byte) bool {
	if len(expectedCheck) != len(keys.PwCheck) {
		return false
	}
	// Constant-time comparison
	var diff byte
	for i := range expectedCheck {
		diff |= expectedCheck[i] ^ keys.PwCheck[i]
	}
	return diff == 0
}

// NewDecrypter creates an AES-CBC decrypter with the given key and IV. The
// key length selects AES-128, AES-192 or AES-256.
func NewDecrypter(key, iv []byte) (cipher.BlockMode, error) {
	if len(iv) != BlockSize {
		return nil, ErrInvalidIVSize
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	return cipher.NewCBCDecrypter(block, iv), nil
}

// DecryptBlock decrypts data using AES-CBC.
// The data length must be a multiple of 16 (AES block size).
// Decryption is done in-place.
func DecryptBlock(data, key, iv []byte) error {
	if len(data)%BlockSize != 0 {
		return ErrInvalidData
	}

	mode, err := NewDecrypter(key, iv)
	if err != nil {
		return err
	}

	mode.CryptBlocks(data, data)
	return nil
}

// DecryptReader wraps an io.Reader with AES-CBC decryption.
type DecryptReader struct {
	r      io.Reader
	mode   cipher.BlockMode
	buf    []byte // Buffer for incomplete blocks
	outbuf []byte // Decrypted output buffer
	block  []byte // Single block buffer
}

// NewDecryptReader creates a new AES-CBC decrypting reader.
func NewDecryptReader(r io.Reader, key, iv []byte) (*DecryptReader, error) {
	mode, err := NewDecrypter(key, iv)
	if err != nil {
		return nil, err
	}

	return &DecryptReader{
		r:     r,
		mode:  mode,
		block: make([]byte, BlockSize),
	}, nil
}

// Read reads and decrypts data.
// Only full AES blocks are decrypted; trailing bytes are buffered.
func (d *DecryptReader) Read(p []byte) (int, error) {
	// Return buffered decrypted data first
	if len(d.outbuf) > 0 {
		n := copy(p, d.outbuf)
		d.outbuf = d.outbuf[n:]
		return n, nil
	}

	// Small reads: use block buffer
	if len(p) < BlockSize {
		// Read one full block
		l := len(d.buf)
		_, err := io.ReadFull(d.r, d.block[l:])
		if err != nil {
			return 0, err
		}
		if l > 0 {
			copy(d.block, d.buf)
			d.buf = nil
		}
		d.mode.CryptBlocks(d.block, d.block)
		n := copy(p, d.block)
		d.outbuf = d.block[n:]
		d.block = make([]byte, BlockSize) // New block buffer
		return n, nil
	}

	// Large reads: decrypt directly into p
	// Round down to block size
	toRead := len(p) - (len(p) % BlockSize)

	// Include any buffered partial block
	l := len(d.buf)
	if l > 0 {
		copy(p, d.buf)
		d.buf = nil
	}

	n, err := io.ReadAtLeast(d.r, p[l:toRead], BlockSize-l)
	if err != nil {
		return 0, err
	}

	n += l
	// Keep any incomplete block for next read
	remainder := n % BlockSize
	if remainder > 0 {
		d.buf = make([]byte, remainder)
		copy(d.buf, p[n-remainder:n])
		n -= remainder
	}

	if n > 0 {
		d.mode.CryptBlocks(p[:n], p[:n])
	}

	return n, nil
}

// EncryptionHeader contains RAR5 encryption header data.
type EncryptionHeader struct {
	Version    int    // Encryption version (should be 0)
	KdfCount   int    // Log2 of PBKDF2 iterations
	Salt       []byte // Salt for key derivation (16 bytes)
	PwCheck    []byte // Password verification value (12 bytes, optional)
	HasPwCheck bool   // Whether password check is present
}

// ParseEncryptionHeader parses a RAR5 encryption header.
// Format: version (vint) + flags (vint) + kdfCount (1 byte) + salt (16 bytes) + [pwCheck (12 bytes)]
func ParseEncryptionHeader(data []byte) (*EncryptionHeader, error) {
	if len(data) < 18 { // Minimum: version + flags + kdfCount + salt
		return nil, ErrInvalidData
	}

	// Read version (should be 0)
	version := int(data[0] & 0x7F)
	pos := 1
	if data[0]&0x80 != 0 {
		// Multi-byte vint, but version should be 0
		return nil, ErrInvalidData
	}

	// Read flags
	flags := int(data[pos] & 0x7F)
	pos++
	if data[pos-1]&0x80 != 0 {
		return nil, ErrInvalidData
	}

	// Read KDF count (1 byte)
	if pos >= len(data) {
		return nil, ErrInvalidData
	}
	kdfCount := int(data[pos])
	pos++

	// Read salt (16 bytes)
	if pos+16 > len(data) {
		return nil, ErrInvalidData
	}
	salt := make([]byte, 16)
	copy(salt, data[pos:pos+16])
	pos += 16

	header := &EncryptionHeader{
		Version:  version,
		KdfCount: kdfCount,
		Salt:     salt,
	}

	// Read password check if present (flag 0x0001)
	if flags&0x0001 != 0 {
		if pos+12 > len(data) {
			return nil, ErrInvalidData
		}
		header.PwCheck = make([]byte, 12)
		copy(header.PwCheck, data[pos:pos+12])
		header.HasPwCheck = true
	}

	return header, nil
}

// SevenZipKey derives the AES-256 key of a 7z archive (7zAES). The key is the
// SHA-256 of rounds copies of salt, the UTF-16LE password and a little-endian
// round counter.
func SevenZipKey(password string, salt []byte, rounds int) []byte {
	buf := slices.Clone(salt)
	for _, c := range utf16.Encode([]rune(password)) {
		buf = binary.LittleEndian.AppendUint16(buf, c)
	}
	n := len(buf)
	buf = append(buf, make([]byte, 8)...)
	h := sha256.New()
	for i := range uint64(rounds) {
		binary.LittleEndian.PutUint64(buf[n:], i)
		h.Write(buf)
	}
	return h.Sum(nil)
}

// RAR3Key derives the AES-128 key and IV of a RAR 2.9 to 4.x archive from the
// password and an 8-byte salt, as unrar's SetKey30 does: 2^18 rounds of SHA-1
// over the UTF-16LE password, the salt and a 3-byte round counter. Every
// 2^14 rounds the low byte of the fifth digest word becomes the next IV byte.
// The key is the first four digest words in little-endian order.
func RAR3Key(password string, salt []byte) (key, iv []byte) {
	const rounds = 0x40000
	var raw []byte
	for _, c := range utf16.Encode([]rune(password)) {
		raw = binary.LittleEndian.AppendUint16(raw, c)
	}
	raw = append(raw, salt...)

	var h rar3SHA1
	h.reset()
	iv = make([]byte, BlockSize)
	for i := range rounds {
		h.write(raw, true)
		h.write([]byte{byte(i), byte(i >> 8), byte(i >> 16)}, false)
		if i%(rounds/BlockSize) == 0 {
			d := h
			iv[i/(rounds/BlockSize)] = byte(d.sum()[4])
		}
	}
	d := h.sum()
	key = make([]byte, 0, 16)
	for _, w := range d[:4] {
		key = binary.LittleEndian.AppendUint32(key, w)
	}
	return key, iv
}

// rar3SHA1 is SHA-1 as RAR 2.9 runs it on the password: a 64-byte block
// hashed straight from the input is overwritten with the last 16 words of
// its message schedule, so passwords of 29 or more characters change from
// round to round.
type rar3SHA1 struct {
	h   [5]uint32
	buf [64]byte
	n   uint64
}

func (s *rar3SHA1) reset() {
	*s = rar3SHA1{h: [5]uint32{0x67452301, 0xEFCDAB89, 0x98BADCFE, 0x10325476, 0xC3D2E1F0}}
}

func (s *rar3SHA1) write(data []byte, rar29 bool) {
	j := int(s.n & 63)
	s.n += uint64(len(data))
	i := 0
	if j+len(data) > 63 {
		i = copy(s.buf[j:], data)
		s.block(s.buf[:])
		for ; i+63 < len(data); i += 64 {
			w := s.block(data[i : i+64])
			if rar29 {
				for k, v := range w {
					binary.LittleEndian.PutUint32(data[i+4*k:], v)
				}
			}
		}
		j = 0
	}
	copy(s.buf[j:], data[i:])
}

func (s *rar3SHA1) sum() [5]uint32 {
	n := s.n
	pad := make([]byte, 1, 72)
	pad[0] = 0x80
	pad = append(pad, make([]byte, (119-n%64)%64)...)
	pad = binary.BigEndian.AppendUint64(pad, n<<3)
	s.write(pad, false)
	return s.h
}

// block hashes one 64-byte block and returns the last 16 words of its
// message schedule.
func (s *rar3SHA1) block(p []byte) [16]uint32 {
	var w [16]uint32
	for i := range w {
		w[i] = binary.BigEndian.Uint32(p[4*i:])
	}
	a, b, c, d, e := s.h[0], s.h[1], s.h[2], s.h[3], s.h[4]
	for i := range 80 {
		if i >= 16 {
			w[i&15] = bits.RotateLeft32(w[(i+13)&15]^w[(i+8)&15]^w[(i+2)&15]^w[i&15], 1)
		}
		var f, k uint32
		switch {
		case i < 20:
			f, k = b&c|^b&d, 0x5A827999
		case i < 40:
			f, k = b^c^d, 0x6ED9EBA1
		case i < 60:
			f, k = b&c|b&d|c&d, 0x8F1BBCDC
		default:
			f, k = b^c^d, 0xCA62C1D6
		}
		a, b, c, d, e = bits.RotateLeft32(a, 5)+f+e+k+w[i&15], a, bits.RotateLeft32(b, 30), c, d
	}
	s.h[0] += a
	s.h[1] += b
	s.h[2] += c
	s.h[3] += d
	s.h[4] += e
	return w
}
