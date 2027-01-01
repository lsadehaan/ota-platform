package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
)

// A TLS 1.2 client as a card has it: TLS_PSK_WITH_AES_128_CBC_SHA256 (RFC 5487)
// with a maximum fragment length of 512 bytes (RFC 6066), no session
// resumption. Go's crypto/tls has no PSK cipher suites. For test servers only:
// it does no more checks than the handshake needs.

const (
	suite       = 0x00ae
	maxFragment = 512

	recChangeCipher = 20
	recAlert        = 21
	recHandshake    = 22
	recData         = 23

	hsClientHello       = 1
	hsServerHello       = 2
	hsServerKeyExchange = 12
	hsServerHelloDone   = 14
	hsClientKeyExchange = 16
	hsFinished          = 20
)

type tlsConn struct {
	c       net.Conn
	log     []byte // handshake messages so far
	hs      []byte // handshake bytes not yet read
	data    []byte // application data not yet read
	in, out *half
}

// half is one direction's keys once its ChangeCipherSpec went by.
type half struct {
	block cipher.Block
	mac   []byte
	seq   uint64
}

// handshake opens a TLS connection with this PSK identity.
func handshake(c net.Conn, identity, psk []byte) (*tlsConn, error) {
	t := &tlsConn{c: c}
	clientRandom := make([]byte, 32)
	if _, err := rand.Read(clientRandom); err != nil {
		return nil, err
	}
	hello := append([]byte{3, 3}, clientRandom...)
	hello = append(hello, 0)                          // no session ID
	hello = append(hello, 0, 2, suite>>8, suite&0xff) // one suite
	hello = append(hello, 1, 0)                       // no compression
	hello = append(hello, 0, 5, 0, 1, 0, 1, 1)        // max_fragment_length: 2^9
	if err := t.sendHandshake(hsClientHello, hello); err != nil {
		return nil, err
	}
	sh, err := t.readHandshake(hsServerHello)
	if err != nil {
		return nil, err
	}
	if len(sh) < 35 || sh[0] != 3 || sh[1] != 3 || len(sh) < 38+int(sh[34]) {
		return nil, errors.New("bad ServerHello")
	}
	serverRandom := bytes.Clone(sh[2:34])
	rest := sh[35+int(sh[34]):]
	if binary.BigEndian.Uint16(rest) != suite {
		return nil, fmt.Errorf("the server chose cipher suite %x", rest[:2])
	}
	if !bytes.Contains(rest[3:], []byte{0, 1, 0, 1, 1}) {
		return nil, errors.New("the server did not accept the fragment length")
	}
	typ, _, err := t.nextHandshake()
	if err == nil && typ == hsServerKeyExchange { // an identity hint
		typ, _, err = t.nextHandshake()
	}
	if err != nil {
		return nil, err
	}
	if typ != hsServerHelloDone {
		return nil, fmt.Errorf("handshake message %d instead of ServerHelloDone", typ)
	}
	if err := t.sendHandshake(hsClientKeyExchange, append([]byte{byte(len(identity) >> 8), byte(len(identity))}, identity...)); err != nil {
		return nil, err
	}

	n := []byte{byte(len(psk) >> 8), byte(len(psk))}
	premaster := bytes.Join([][]byte{n, make([]byte, len(psk)), n, psk}, nil) // RFC 4279 2
	master := prf(premaster, "master secret", append(bytes.Clone(clientRandom), serverRandom...), 48)
	keys := prf(master, "key expansion", append(bytes.Clone(serverRandom), clientRandom...), 2*32+2*16)
	half1 := func(mac, key []byte) (*half, error) {
		b, err := aes.NewCipher(key)
		return &half{block: b, mac: mac}, err
	}
	out, err := half1(keys[:32], keys[64:80])
	if err != nil {
		return nil, err
	}
	in, err := half1(keys[32:64], keys[80:96])
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(t.log)
	if err := t.writeRecord(recChangeCipher, []byte{1}); err != nil {
		return nil, err
	}
	t.out = out
	if err := t.sendHandshake(hsFinished, prf(master, "client finished", sum[:], 12)); err != nil {
		return nil, err
	}
	sum = sha256.Sum256(t.log)
	typ, b, err := t.readRecord()
	if err != nil {
		return nil, err
	}
	if typ != recChangeCipher || len(b) != 1 || len(t.hs) != 0 {
		return nil, errors.New("no ChangeCipherSpec from the server")
	}
	t.in = in
	fin, err := t.readHandshake(hsFinished)
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(fin, prf(master, "server finished", sum[:], 12)) != 1 {
		return nil, errors.New("wrong Finished of the server")
	}
	t.log = nil
	return t, nil
}

func (t *tlsConn) sendHandshake(typ byte, body []byte) error {
	m := append([]byte{typ, byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...)
	t.log = append(t.log, m...)
	return t.writeRecords(recHandshake, m)
}

func (t *tlsConn) readHandshake(want byte) ([]byte, error) {
	typ, b, err := t.nextHandshake()
	if err == nil && typ != want {
		err = fmt.Errorf("handshake message %d, want %d", typ, want)
	}
	return b, err
}

func (t *tlsConn) nextHandshake() (byte, []byte, error) {
	for {
		if len(t.hs) >= 4 {
			n := 4 + int(t.hs[1])<<16 + int(t.hs[2])<<8 + int(t.hs[3])
			if n > 1<<14 {
				return 0, nil, errors.New("handshake message too long")
			}
			if len(t.hs) >= n {
				m := t.hs[:n]
				t.hs = t.hs[n:]
				t.log = append(t.log, m...)
				return m[0], m[4:], nil
			}
		}
		typ, b, err := t.readRecord()
		if err != nil {
			return 0, nil, err
		}
		if typ != recHandshake {
			return 0, nil, fmt.Errorf("record type %d during the handshake", typ)
		}
		t.hs = append(t.hs, b...)
	}
}

// writeRecords sends b in records of at most maxFragment bytes, in one write.
func (t *tlsConn) writeRecords(typ byte, b []byte) error {
	var out []byte
	for len(b) > 0 {
		n := min(len(b), maxFragment)
		r, err := t.record(typ, b[:n])
		if err != nil {
			return err
		}
		out, b = append(out, r...), b[n:]
	}
	_, err := t.c.Write(out)
	return err
}

func (t *tlsConn) writeRecord(typ byte, b []byte) error { return t.writeRecords(typ, b) }

func (t *tlsConn) record(typ byte, b []byte) ([]byte, error) {
	if t.out != nil {
		var err error
		if b, err = t.out.seal(typ, b); err != nil {
			return nil, err
		}
	}
	return append([]byte{typ, 3, 3, byte(len(b) >> 8), byte(len(b))}, b...), nil
}

func (t *tlsConn) readRecord() (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(t.c, h[:]); err != nil {
		return 0, nil, err
	}
	n := int(h[3])<<8 | int(h[4])
	if n > maxFragment+16+32+16 {
		return 0, nil, fmt.Errorf("record of %d bytes, the limit is %d of data", n, maxFragment)
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(t.c, b); err != nil {
		return 0, nil, err
	}
	if t.in != nil {
		var err error
		if b, err = t.in.open(h[0], b); err != nil {
			return 0, nil, err
		}
	}
	if h[0] == recAlert {
		if len(b) == 2 && b[1] == 0 {
			return 0, nil, io.EOF // close_notify
		}
		return 0, nil, fmt.Errorf("alert %x from the server", b)
	}
	return h[0], b, nil
}

// header is the MAC's input before the data (RFC 5246 6.2.3.1).
func (h *half) header(typ byte, n int) []byte {
	b := binary.BigEndian.AppendUint64(nil, h.seq)
	h.seq++
	return append(b, typ, 3, 3, byte(n>>8), byte(n))
}

func (h *half) seal(typ byte, data []byte) ([]byte, error) {
	m := hmac.New(sha256.New, h.mac)
	m.Write(h.header(typ, len(data)))
	m.Write(data)
	out := make([]byte, 16, 16+len(data)+32+16)
	if _, err := rand.Read(out); err != nil {
		return nil, err
	}
	out = m.Sum(append(out, data...))
	pad := 16 - len(out)%16
	out = append(out, bytes.Repeat([]byte{byte(pad - 1)}, pad)...)
	cipher.NewCBCEncrypter(h.block, out[:16]).CryptBlocks(out[16:], out[16:])
	return out, nil
}

func (h *half) open(typ byte, b []byte) ([]byte, error) {
	if len(b) < 16+48 || len(b)%16 != 0 {
		return nil, errors.New("wrong length of a record")
	}
	iv, b := b[:16], b[16:]
	cipher.NewCBCDecrypter(h.block, iv).CryptBlocks(b, b)
	n := len(b) - int(b[len(b)-1]) - 1 - 32
	if n < 0 {
		return nil, errors.New("wrong padding of a record")
	}
	m := hmac.New(sha256.New, h.mac)
	m.Write(h.header(typ, n))
	m.Write(b[:n])
	if !hmac.Equal(m.Sum(nil), b[n:n+32]) {
		return nil, errors.New("wrong MAC of a record")
	}
	return b[:n], nil
}

// Read returns application data (io.Reader).
func (t *tlsConn) Read(p []byte) (int, error) {
	for len(t.data) == 0 {
		typ, b, err := t.readRecord()
		if err != nil {
			return 0, err
		}
		if typ != recData {
			return 0, fmt.Errorf("record type %d instead of data", typ)
		}
		t.data = b
	}
	n := copy(p, t.data)
	t.data = t.data[n:]
	return n, nil
}

// Write sends application data (io.Writer).
func (t *tlsConn) Write(p []byte) (int, error) {
	if err := t.writeRecords(recData, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close says goodbye (close_notify) and closes the connection.
func (t *tlsConn) Close() error {
	_ = t.writeRecord(recAlert, []byte{1, 0})
	return t.c.Close()
}

// prf is the TLS 1.2 PRF with SHA-256 (RFC 5246 5).
func prf(secret []byte, label string, seed []byte, n int) []byte {
	seed = append([]byte(label), seed...)
	sum := func(b ...[]byte) []byte {
		m := hmac.New(sha256.New, secret)
		for _, x := range b {
			m.Write(x)
		}
		return m.Sum(nil)
	}
	var out []byte
	for a := sum(seed); len(out) < n; a = sum(a) {
		out = append(out, sum(a, seed)...)
	}
	return out[:n]
}
