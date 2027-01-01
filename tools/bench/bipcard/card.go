package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"time"
)

// trigger is what a card needs of the administration session triggering
// parameters (GlobalPlatform Amendment B table 3-3).
type trigger struct {
	addr     string
	buffer   int
	identity []byte
	host     string
	agent    string
	uri      string
}

// tlvs calls f for each TLV of b. Tags are one byte; the comprehension flag is
// taken off only by those who ask for it.
func tlvs(b []byte, f func(tag byte, v []byte) error) error {
	for len(b) > 0 {
		if len(b) < 2 {
			return errors.New("the trigger ends within a TLV")
		}
		tag, n, h := b[0], int(b[1]), 2
		if k := n & 0x7f; n >= 0x80 {
			if k == 0 || k > 2 || len(b) < 2+k {
				return errors.New("bad length in the trigger")
			}
			n = 0
			for _, x := range b[2 : 2+k] {
				n = n<<8 | int(x)
			}
			h += k
		}
		if len(b) < h+n {
			return errors.New("the trigger ends within a TLV")
		}
		if err := f(tag, b[h:h+n]); err != nil {
			return err
		}
		b = b[h+n:]
	}
	return nil
}

func parseTrigger(b []byte) (*trigger, error) {
	t := &trigger{}
	var ip net.IP
	port := 0
	var walk func(tag byte, v []byte) error
	walk = func(tag byte, v []byte) error {
		switch tag {
		case 0x81, 0x83, 0x89:
			return tlvs(v, walk)
		case 0x84:
			return tlvs(v, func(tag byte, v []byte) error {
				switch {
				case tag&0x7f == 0x39 && len(v) == 2:
					t.buffer = int(binary.BigEndian.Uint16(v))
				case tag&0x7f == 0x3c && len(v) == 3 && v[0] == 2:
					port = int(binary.BigEndian.Uint16(v[1:]))
				case tag&0x7f == 0x3e && (len(v) == 5 && v[0] == 0x21 || len(v) == 17 && v[0] == 0x57):
					ip = net.IP(v[1:])
				}
				return nil
			})
		case 0x85:
			if len(v) < 1 || len(v) < 1+int(v[0]) {
				return errors.New("bad PSK identity in the trigger")
			}
			t.identity = v[1 : 1+int(v[0])]
		case 0x8a:
			t.host = string(v)
		case 0x8b:
			t.agent = string(v)
		case 0x8c:
			t.uri = string(v)
		}
		return nil
	}
	if err := tlvs(b, walk); err != nil {
		return nil, err
	}
	if ip == nil || port == 0 || len(t.identity) == 0 || t.uri == "" || t.buffer == 0 {
		return nil, errors.New("the trigger has no address, port, buffer size, PSK identity or URI")
	}
	t.addr = net.JoinHostPort(ip.String(), fmt.Sprint(port))
	return t, nil
}

// session is what happened in one admin session.
type session struct {
	scripts, apdus, script int // scripts, commands in them, bytes of these commands
	down, up               int64
	connect, handshake     time.Duration
	err                    error
}

// counted counts the bytes of the channel and gives the card at most its buffer
// at a time.
type counted struct {
	net.Conn
	buffer   int
	down, up int64
}

func (c *counted) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p[:min(len(p), c.buffer)])
	c.down += int64(n)
	return n, err
}

func (c *counted) Write(p []byte) (int, error) {
	sent := 0
	for len(p) > 0 {
		n, err := c.Conn.Write(p[:min(len(p), c.buffer)])
		sent, c.up = sent+n, c.up+int64(n)
		if err != nil {
			return sent, err
		}
		p = p[n:]
	}
	return sent, nil
}

// maxScript is the longest script that a card takes.
const maxScript = 1 << 20

// run is one admin session of a card: connect, handshake, and scripts until the
// server has no more.
func (t *trigger) run(psk []byte, timeout time.Duration) (s session) {
	start := time.Now()
	c, err := net.DialTimeout("tcp", t.addr, timeout)
	if err != nil {
		s.err = fmt.Errorf("connect: %w", err)
		return s
	}
	s.connect = time.Since(start)
	cc := &counted{Conn: c, buffer: t.buffer}
	defer func() { s.down, s.up = cc.down, cc.up }()
	_ = c.SetDeadline(start.Add(timeout))
	start = time.Now()
	tc, err := handshake(cc, t.identity, psk)
	if err != nil {
		_ = c.Close()
		s.err = fmt.Errorf("TLS handshake: %w", err)
		return s
	}
	defer func() { _ = tc.Close() }()
	s.handshake = time.Since(start)
	if err := t.admin(tc, &s); err != nil {
		s.err = fmt.Errorf("admin session: %w", err)
	}
	return s
}

const protocol = "globalplatform-remote-admin/1.0"

// admin runs the HTTP session (Amendment B 3.4).
func (t *trigger) admin(c io.ReadWriter, s *session) error {
	r := bufio.NewReader(c)
	uri, results := t.uri, []byte(nil)
	resultType := ""
	for {
		var b bytes.Buffer
		fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: %s\r\nX-Admin-Protocol: %s\r\n", uri, t.host, protocol)
		if t.agent != "" {
			fmt.Fprintf(&b, "X-Admin-From: %s\r\n", t.agent)
		}
		if results == nil {
			b.WriteString("Content-Length: 0\r\n\r\n")
		} else {
			fmt.Fprintf(&b, "Content-Type: %s\r\nTransfer-Encoding: chunked\r\nX-Admin-Script-Status: ok\r\n\r\n", resultType)
			w := httputil.NewChunkedWriter(&b)
			_, _ = w.Write(results)
			_ = w.Close()
			b.WriteString("\r\n")
		}
		if _, err := c.Write(b.Bytes()); err != nil {
			return err
		}
		resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodPost})
		if err != nil {
			return err
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxScript+1))
		_ = resp.Body.Close()
		if err != nil {
			return err
		}
		if len(body) > maxScript {
			return fmt.Errorf("the script has more than %d bytes", maxScript)
		}
		if resp.StatusCode == http.StatusNoContent {
			if s.scripts == 0 {
				return errors.New("the server had no script")
			}
			return nil
		}
		uri = resp.Header.Get("X-Admin-Next-URI")
		if resp.StatusCode != http.StatusOK || uri == "" {
			return fmt.Errorf("HTTP %d, next URI %q", resp.StatusCode, uri)
		}
		typ := resp.Header.Get("Content-Type")
		resultType = strings.Replace(strings.Replace(typ, "command-data", "response-data", 1), "content-mgt", "content-mgt-response", 1)
		n, bytes, out, err := execute(body)
		if err != nil {
			return err
		}
		results = out
		s.scripts++
		s.apdus += n
		s.script += bytes
	}
}

// execute runs a command script in expanded format, indefinite length coding
// (TS 102 226 5.2.1): AE 80, commands as 22 <length> <C-APDU>, 00 00. Every
// command ends with 9000; a READ BINARY returns zeros.
func execute(script []byte) (n, size int, results []byte, err error) {
	if len(script) < 4 || script[0] != 0xae || script[1] != 0x80 || !bytes.HasSuffix(script, []byte{0, 0}) {
		return 0, 0, nil, errors.New("not a command script of indefinite length")
	}
	results = []byte{0xaf, 0x80}
	err = tlvs(script[2:len(script)-2], func(tag byte, a []byte) error {
		if tag != 0x22 || len(a) < 4 {
			return fmt.Errorf("unexpected object %02x in the script", tag)
		}
		n++
		size += len(a)
		var data []byte
		if a[1] == 0xb0 && len(a) == 5 {
			if data = make([]byte, a[4]); a[4] == 0 {
				data = make([]byte, 256)
			}
		}
		data = append(data, 0x90, 0x00)
		results = append(results, 0x23)
		switch {
		case len(data) > 255:
			results = append(results, 0x82, byte(len(data)>>8))
		case len(data) > 127:
			results = append(results, 0x81)
		}
		results = append(append(results, byte(len(data))), data...)
		return nil
	})
	return n, size, append(results, 0, 0), err
}
