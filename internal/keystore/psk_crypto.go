package keystore

import (
	"crypto/aes"
	"crypto/cipher"
	"fmt"
)

func cbcZeroIV(key, in []byte) ([]byte, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(in)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("keystore: %d bytes is not a whole number of blocks", len(in))
	}
	out := make([]byte, len(in))
	cipher.NewCBCEncrypter(b, make([]byte, aes.BlockSize)).CryptBlocks(out, in)
	return out, nil
}
