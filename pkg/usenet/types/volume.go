package types

import "github.com/sirrobot01/decypharr/pkg/storage"

type Volume struct {
	Index         int
	Name          string
	Size          int64
	Segments      []storage.NZBSegment
	IsEncrypted   bool   // True if data is encrypted
	EncryptionKey []byte // AES-256 key for decryption (32 bytes)
	EncryptionIV  []byte // AES IV for decryption (16 bytes)
}
