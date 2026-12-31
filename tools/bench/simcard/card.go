package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
)

// The card's side of TS 102 225 with AES. It does not use pkg/gsm0348, so
// that a mistake there does not hide itself.

const (
	rscOK      = 0x00
	rscBadCC   = 0x01
	rscCNTRLow = 0x02

	idLen = 4 // the last bytes of a benchmark command name it in the card's record
)

// benchCommand is what the benchmark sends before the name: SELECT EF 6F7B and
// UPDATE BINARY of 12 bytes.
var benchCommand = []byte{0x00, 0xa4, 0x00, 0x0c, 0x02, 0x6f, 0x7b, 0x00, 0xd6, 0x00, 0x00, 0x0c, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}

// card is what a card keeps: the highest counter it has accepted and the
// commands it ran, in order: by name, or "?" and all of it if it is not
// exactly one benchmark command.
type card struct {
	mu      sync.Mutex
	counter uint64
	ran     []string
}

type command struct {
	spi2    byte
	tar     []byte
	counter []byte
	data    []byte
}

// open checks and deciphers a command packet (TP-UD with its header).
func open(ud []byte, kic, kid []byte) (*command, error) {
	if len(ud) < 3 || !bytes.Equal(ud[:3], []byte{0x02, 0x70, 0x00}) {
		return nil, errors.New("not a command packet in one SMS")
	}
	p := ud[3:]
	if len(p) < 10 || int(binary.BigEndian.Uint16(p)) != len(p)-2 {
		return nil, errors.New("wrong length of the command packet")
	}
	// Ciphered, CC, counter higher; AES for both keys.
	if p[2] != 21 || p[3] != 0x16 || p[5]&0x0f != 0x02 || p[6]&0x0f != 0x02 {
		return nil, fmt.Errorf("security not supported by this card: CHL %d, SPI %02x, KIc %02x, KID %02x", p[2], p[3], p[5], p[6])
	}
	head, body := p[:10], bytes.Clone(p[10:])
	if len(body) < 16 || len(body)%16 != 0 {
		return nil, errors.New("wrong length of the ciphered part")
	}
	block, err := aes.NewCipher(kic)
	if err != nil {
		return nil, err
	}
	cipher.NewCBCDecrypter(block, make([]byte, 16)).CryptBlocks(body, body)
	c := &command{spi2: p[4], tar: p[7:10], counter: body[:5]}
	signed := bytes.Join([][]byte{head, body[:6], body[14:]}, nil)
	if want, err := cmac(kid, signed); err != nil || !bytes.Equal(want[:8], body[6:14]) {
		return c, errors.Join(errors.New("wrong CC"), err)
	}
	if int(body[5]) > len(body)-14 {
		return nil, errors.New("wrong padding counter")
	}
	c.data = body[14 : len(body)-int(body[5])]
	return c, nil
}

// run accepts the command if its counter is higher than any before
// (SPI1 b5b4 = 10) and returns the response status code.
func (c *card) run(cmd *command) byte {
	n := binary.BigEndian.Uint64(append([]byte{0, 0, 0}, cmd.counter...))
	c.mu.Lock()
	defer c.mu.Unlock()
	if n <= c.counter {
		return rscCNTRLow
	}
	c.counter = n
	ran := "?" + hex.EncodeToString(cmd.data)
	if name, ok := bytes.CutPrefix(cmd.data, benchCommand); ok && len(name) == idLen {
		ran = hex.EncodeToString(name)
	}
	c.ran = append(c.ran, ran)
	return rscOK
}

// answer builds the response packet that SPI2 asks for, or nil.
func answer(cmd *command, rsc byte, kic, kid []byte) ([]byte, error) {
	switch cmd.spi2 & 0x03 {
	case 0:
		return nil, nil
	case 2:
		if rsc == rscOK {
			return nil, nil
		}
	}
	var data []byte
	if rsc == rscOK {
		data = []byte{0x02, 0x90, 0x00} // two commands run, the last with 9000
	}
	signed, ciphered := cmd.spi2&0x0c == 0x08, cmd.spi2&0x10 != 0
	if cmd.spi2&0x0c != 0 && !signed {
		return nil, fmt.Errorf("PoR security not supported by this card: SPI2 %02x", cmd.spi2)
	}
	sig := 0
	if signed {
		sig = 8
	}
	pad := 0
	if r := (7 + sig + len(data)) % 16; ciphered && r != 0 {
		pad = 16 - r
	}
	rhl := 10 + sig
	head := binary.BigEndian.AppendUint16(nil, uint16(1+rhl+len(data)+pad))
	head = append(append(head, byte(rhl)), cmd.tar...)
	fixed := append(bytes.Clone(cmd.counter), byte(pad), rsc)
	data = append(data, make([]byte, pad)...)
	udh := []byte{0x02, 0x71, 0x00}
	rest := bytes.Clone(fixed)
	if signed {
		mac, err := cmac(kid, bytes.Join([][]byte{udh, head, fixed, data}, nil))
		if err != nil {
			return nil, err
		}
		rest = append(rest, mac[:8]...)
	}
	rest = append(rest, data...)
	if ciphered {
		block, err := aes.NewCipher(kic)
		if err != nil {
			return nil, err
		}
		cipher.NewCBCEncrypter(block, make([]byte, 16)).CryptBlocks(rest, rest)
	}
	return bytes.Join([][]byte{udh, head, rest}, nil), nil
}

// cmac is AES-CMAC (RFC 4493).
func cmac(key, msg []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	double := func(b []byte) []byte {
		out, carry := make([]byte, 16), byte(0)
		for i := 15; i >= 0; i-- {
			out[i], carry = b[i]<<1|carry, b[i]>>7
		}
		out[15] ^= carry * 0x87
		return out
	}
	k := make([]byte, 16)
	block.Encrypt(k, k)
	k = double(k)
	msg = bytes.Clone(msg)
	if len(msg) == 0 || len(msg)%16 != 0 {
		k = double(k)
		msg = append(msg, 0x80)
		msg = append(msg, make([]byte, (16-len(msg)%16)%16)...)
	}
	for i := range k {
		msg[len(msg)-16+i] ^= k[i]
	}
	cipher.NewCBCEncrypter(block, make([]byte, 16)).CryptBlocks(msg, msg)
	return msg[len(msg)-16:], nil
}
