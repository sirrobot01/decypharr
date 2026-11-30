package types

import "github.com/sirrobot01/decypharr/pkg/storage"

type Volume struct {
	Index         int
	Name          string
	Size          int64
	Segments      []storage.NZBSegment
	IsEncrypted   bool   // True if data is encrypted
	EncryptionKey []byte // AES key: 16 bytes for RAR4, 32 for RAR5 and 7z
	EncryptionIV  []byte // AES IV for decryption (16 bytes)
}
