package main

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

const testPSK = "7e24067817fae0d743d6ce1f32539163" // the lab's public test key

// server is openssl s_server with TLS 1.2 PSK; what it gets and sends goes over its
// standard input and output.
func server(t *testing.T) (addr string, in io.WriteCloser, out *bufio.Reader) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("s_server does not read from a pipe on Windows")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr = l.Addr().String()
	_ = l.Close()
	cmd := exec.Command("openssl", "s_server", "-accept", addr, "-tls1_2", "-nocert", "-quiet",
		"-psk_identity", "card-1", "-psk", testPSK, "-cipher", "PSK-AES128-CBC-SHA256")
	if in, err = cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("openssl: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return addr, in, bufio.NewReader(stdout)
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			return c
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("openssl s_server does not listen")
	return nil
}

// A whole admin session with OpenSSL as the server: two scripts, the results of
// each, then no more work.
func TestSession(t *testing.T) {
	addr, in, out := server(t)
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscan(port, &p)
	ip := net.ParseIP(host).To4()
	conn := append([]byte{0x35, 1, 3, 0x39, 2, 0x05, 0x78, 0x3c, 3, 2, byte(p >> 8), byte(p), 0x3e, 5, 0x21}, ip...)
	tlv := func(tag byte, v ...[]byte) []byte {
		var b []byte
		for _, x := range v {
			b = append(b, x...)
		}
		return append([]byte{tag, 0x81, byte(len(b))}, b...)
	}
	tr, err := parseTrigger(tlv(0x81, tlv(0x83, tlv(0x84, conn), tlv(0x85, []byte("\x06card-1\x02\x40\x01")),
		tlv(0x89, tlv(0x8a, []byte("ras")), tlv(0x8b, []byte("//agent")), tlv(0x8c, []byte("/admin"))))))
	if err != nil {
		t.Fatal(err)
	}
	if tr.addr != addr || tr.buffer != 1400 || string(tr.identity) != "card-1" || tr.host != "ras" || tr.agent != "//agent" || tr.uri != "/admin" {
		t.Fatalf("trigger %+v", tr)
	}
	_ = dial(t, addr).Close()

	// SELECT and an UPDATE BINARY of 200 bytes, so that records of 512 split it
	apdus := "2207" + "00a4000c026f7b" + "2281cd" + "00d60000c8" + strings.Repeat("ff", 200)
	script, _ := hex.DecodeString("ae80" + strings.Repeat(apdus, 3) + "0000")
	answer := "af80" + strings.Repeat("23029000", 6) + "0000"
	serverErr := make(chan error, 1)
	go func() {
		serverErr <- func() error {
			for i, want := range []string{"", answer, answer} {
				req, err := http.ReadRequest(out)
				if err != nil {
					return err
				}
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return err
				}
				if got := hex.EncodeToString(body); got != want || req.Header.Get("X-Admin-Protocol") != protocol {
					return fmt.Errorf("request %d: body %s, header %v", i, got, req.Header)
				}
				if i > 0 && (req.URL.Path != fmt.Sprint("/next/", i) || req.Header.Get("Content-Type") != "application/vnd.etsi.scp.response-data;version=1.0") {
					return fmt.Errorf("request %d: %s, header %v", i, req.URL, req.Header)
				}
				if i == 2 {
					_, err = io.WriteString(in, "HTTP/1.1 204 No Content\r\n\r\n")
				} else {
					_, err = fmt.Fprintf(in, "HTTP/1.1 200 OK\r\nContent-Type: application/vnd.etsi.scp.command-data;version=1.0\r\n"+
						"X-Admin-Next-URI: /next/%d\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", i+1, len(script), script)
				}
				if err != nil {
					return err
				}
			}
			return nil
		}()
	}()
	psk, _ := hex.DecodeString(testPSK)
	s := tr.run(psk, 10*time.Second)
	if s.err != nil {
		t.Fatal(s.err)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	if s.scripts != 2 || s.apdus != 12 || s.script != 2*3*(7+205) || s.down < int64(2*len(script)) {
		t.Fatalf("session %+v", s)
	}
}

func TestWrongPSK(t *testing.T) {
	addr, _, _ := server(t)
	c := dial(t, addr)
	defer func() { _ = c.Close() }()
	if _, err := handshake(c, []byte("card-1"), make([]byte, 16)); err == nil {
		t.Fatal("a wrong PSK was accepted")
	}
}
