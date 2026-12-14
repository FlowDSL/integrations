package sftp

import (
	"crypto/rand"
	"encoding/hex"
)

func randomName() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
