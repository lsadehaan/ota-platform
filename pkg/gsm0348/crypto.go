package gsm0348

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/subtle"
	"fmt"
	"hash/crc32"
)

// Cryptographic primitives of TS 102 225 5.1.2 / 5.1.3:
//   - DES / 3DES (outer CBC, 2 or 3 keys) / AES in CBC mode with an all-zero
//     IV for ciphering;
//   - the CC is the last block of a CBC-MAC with the same DES-family cipher
//     (zero padding to 8 octets), or AES-CMAC (NIST SP 800-38B);
//   - the RC is a CRC-32.

const ccLen = 8 // CC length used for all algorithms

// effectiveAlgo resolves the algorithm of a KIc/KID. CipherAES_CBC selects
// AES even when the algorithm byte was left at its DES default.
func effectiveAlgo(algo byte, mode CipherMode) byte {
	if mode == CipherAES_CBC {
		return AlgoAES
	}
	return algo
}

func newBlockCipher(algo byte, mode CipherMode, key []byte) (cipher.Block, error) {
	switch effectiveAlgo(algo, mode) {
	case AlgoAES:
		switch len(key) {
		case 16, 24, 32:
			return aes.NewCipher(key)
		default:
			return nil, fmt.Errorf("gsm0348: AES key must be 16, 24 or 32 bytes, got %d", len(key))
		}
	case AlgoDES:
		switch mode {
		case CipherDES_CBC:
			if len(key) < 8 {
				return nil, fmt.Errorf("gsm0348: DES key must be 8 bytes, got %d", len(key))
			}
			return des.NewCipher(key[:8])
		case Cipher3DES_CBC_2Keys:
			if len(key) < 16 {
				return nil, fmt.Errorf("gsm0348: 3DES 2-key requires a 16-byte key, got %d", len(key))
			}
			k := make([]byte, 24)
			copy(k, key[:16])
			copy(k[16:], key[:8])
			return des.NewTripleDESCipher(k)
		case Cipher3DES_CBC_3Keys:
			if len(key) < 24 {
				return nil, fmt.Errorf("gsm0348: 3DES 3-key requires a 24-byte key, got %d", len(key))
			}
			return des.NewTripleDESCipher(key[:24])
		}
		return nil, fmt.Errorf("gsm0348: unsupported DES mode %d", mode)
	default:
		return nil, fmt.Errorf("gsm0348: unsupported algorithm 0x%02x (implicit algorithms need explicit configuration)", algo)
	}
}

// cipherBlockSize returns the block size of the KIc algorithm.
func cipherBlockSize(algo byte, mode CipherMode) int {
	if effectiveAlgo(algo, mode) == AlgoAES {
		return aes.BlockSize
	}
	return des.BlockSize
}

func cbcEncrypt(algo byte, mode CipherMode, key, data []byte) ([]byte, error) {
	block, err := newBlockCipher(algo, mode, key)
	if err != nil {
		return nil, err
	}
	if len(data)%block.BlockSize() != 0 {
		return nil, fmt.Errorf("gsm0348: data length %d is not a multiple of the block size %d", len(data), block.BlockSize())
	}
	out := make([]byte, len(data))
	cipher.NewCBCEncrypter(block, make([]byte, block.BlockSize())).CryptBlocks(out, data)
	return out, nil
}

func cbcDecrypt(algo byte, mode CipherMode, key, data []byte) ([]byte, error) {
	block, err := newBlockCipher(algo, mode, key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%block.BlockSize() != 0 {
		return nil, fmt.Errorf("gsm0348: ciphertext length %d is not a multiple of the block size %d", len(data), block.BlockSize())
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, make([]byte, block.BlockSize())).CryptBlocks(out, data)
	return out, nil
}

// computeMAC returns the full MAC (8 bytes for DES family, 16 for AES-CMAC)
// over data, applying the algorithm's padding.
func computeMAC(algo byte, mode CipherMode, key, data []byte) ([]byte, error) {
	block, err := newBlockCipher(algo, mode, key)
	if err != nil {
		return nil, err
	}
	if effectiveAlgo(algo, mode) == AlgoAES {
		return aesCMAC(block, data), nil
	}
	// DES-family CBC-MAC, zero padded to the block size.
	bs := block.BlockSize()
	padded := make([]byte, (len(data)+bs-1)/bs*bs)
	copy(padded, data)
	if len(padded) == 0 {
		padded = make([]byte, bs)
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, make([]byte, bs)).CryptBlocks(out, padded)
	return out[len(out)-bs:], nil
}

// aesCMAC implements CMAC (NIST SP 800-38B / RFC 4493) for a 128-bit block cipher.
func aesCMAC(block cipher.Block, msg []byte) []byte {
	const bs = 16
	l := make([]byte, bs)
	block.Encrypt(l, l)
	k1 := cmacDouble(l)
	k2 := cmacDouble(k1)

	n := (len(msg) + bs - 1) / bs
	complete := n > 0 && len(msg)%bs == 0
	if n == 0 {
		n = 1
	}
	last := make([]byte, bs)
	if complete {
		copy(last, msg[(n-1)*bs:])
		subtle.XORBytes(last, last, k1)
	} else {
		rem := msg[(n-1)*bs:]
		copy(last, rem)
		last[len(rem)] = 0x80
		subtle.XORBytes(last, last, k2)
	}
	x := make([]byte, bs)
	for i := 0; i < n-1; i++ {
		subtle.XORBytes(x, x, msg[i*bs:(i+1)*bs])
		block.Encrypt(x, x)
	}
	subtle.XORBytes(x, x, last)
	block.Encrypt(x, x)
	return x
}

func cmacDouble(in []byte) []byte {
	out := make([]byte, len(in))
	var carry byte
	for i := len(in) - 1; i >= 0; i-- {
		out[i] = in[i]<<1 | carry
		carry = in[i] >> 7
	}
	if carry != 0 {
		out[len(out)-1] ^= 0x87
	}
	return out
}

func computeRC(data []byte) []byte {
	v := crc32.ChecksumIEEE(data)
	return []byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}
}

// algoName and macModeName/cipherModeName name the operation for a CryptoProvider.
func algoName(algo byte, mode CipherMode) string {
	if effectiveAlgo(algo, mode) == AlgoAES {
		return "AES"
	}
	return "DES"
}

func cipherModeName(algo byte, mode CipherMode) string {
	if effectiveAlgo(algo, mode) == AlgoAES {
		return "AES_CBC"
	}
	switch mode {
	case Cipher3DES_CBC_2Keys:
		return "TRIPLE_DES_CBC_2_KEYS"
	case Cipher3DES_CBC_3Keys:
		return "TRIPLE_DES_CBC_3_KEYS"
	default:
		return "DES_CBC"
	}
}

func macModeName(algo byte, mode CipherMode) string {
	if effectiveAlgo(algo, mode) == AlgoAES {
		return "AES_CMAC"
	}
	return cipherModeName(algo, mode)
}
