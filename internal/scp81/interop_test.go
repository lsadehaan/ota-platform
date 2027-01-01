//go:build scp81interop

package scp81

// Interop tests: the real scp81-tlsd (SCP81_TLSD; CI uses the ASan/UBSan
// build) in front of the admin server, driven by independent TLS clients:
// OpenSSL s_client, GnuTLS gnutls-cli, Mbed TLS ssl_client2
// (MBEDTLS_SSL_CLIENT2) and the G4/G6/G8 vector scenarios
// (cmd/scp81-tlsd/interop/replay_adaptive.py, SCP81_PYTHON >= 3.13). Every
// tool is required: a missing one fails the test. The listen addresses are
// SCP81_INTEROP_ADDR and SCP81_INTEROP_NULL_ADDR (lab: 127.0.10.61:8443 and
// 127.0.10.61:8444).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
	"ota-platform/pkg/expanded"
	"ota-platform/pkg/scp81"
)

func envOrDefault(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func requireTool(t *testing.T, env, def string) string {
	t.Helper()
	v := envOrDefault(env, def)
	if v == "" {
		t.Fatalf("%s is not set", env)
	}
	p, err := exec.LookPath(v)
	if err != nil {
		t.Fatalf("%s: %v", env, err)
	}
	return p
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startTLSD runs the terminator on addr for the env's sockets; at cleanup it
// fails the test on any sanitizer report and checks no PSK was logged.
func startTLSD(t *testing.T, e *env, addr string, extra ...string) {
	t.Helper()
	bin := requireTool(t, "SCP81_TLSD", "")
	args := append([]string{"--listen", addr, "--socket-dir", e.dir, "--handshake-timeout", "5", "--idle-timeout", "10"}, extra...)
	cmd := exec.Command(bin, args...)
	logs := &lockedBuf{}
	cmd.Stdout, cmd.Stderr = logs, logs
	cmd.Env = append(os.Environ(), "ASAN_OPTIONS=detect_leaks=1:abort_on_error=0", "UBSAN_OPTIONS=print_stacktrace=1")
	must(t, cmd.Start())
	t.Cleanup(func() {
		_ = cmd.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		out := logs.String()
		for _, bad := range []string{"AddressSanitizer", "runtime error:", "LeakSanitizer"} {
			if strings.Contains(out, bad) {
				t.Errorf("scp81-tlsd %s: sanitizer report:\n%s", addr, out)
			}
		}
		for _, psk := range neverLogged {
			if strings.Contains(strings.ToLower(out), hex.EncodeToString(psk)) {
				t.Errorf("scp81-tlsd logged a PSK")
			}
		}
		t.Logf("scp81-tlsd %s log:\n%s", addr, out)
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("tcp", addr)
		if err == nil {
			_ = c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("scp81-tlsd does not listen on %s: %v\n%s", addr, err, logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

var wrongPSK = mustHex("00112233445566778899aabbccddeeff")

// neverLogged are the PSKs the terminator's log must not hold.
var neverLogged = [][]byte{labPSK40, wrongPSK}

// labEnv: the card of the vectors (lab EID, ISD, KVN 40) behind a terminator.
func labEnv(t *testing.T) (*env, string, string) {
	t.Helper()
	e := newEnvEID(t, twoStepPlan(t), labEID)
	addr := envOrDefault("SCP81_INTEROP_ADDR", "127.0.0.1:18443")
	nullAddr := envOrDefault("SCP81_INTEROP_NULL_ADDR", "127.0.0.1:18444")
	startTLSD(t, e, addr)
	startTLSD(t, e, nullAddr, "--allow-null")
	return e, addr, nullAddr
}

// newCampaign stores a running scp81 campaign with plan; returns its ID.
func (e *env) newCampaign(plan *Plan) string {
	tp, _ := json.Marshal(map[string]any{"scp81": plan})
	var id string
	must(e.t, e.db.Raw(`INSERT INTO campaigns (name, campaign_type, status, template_params) VALUES (?, 'scp81', 'running', ?) RETURNING id::text`,
		fmt.Sprintf("interop-%d", time.Now().UnixNano()), tp).Scan(&id).Error)
	return id
}

func (e *env) arm(plan *Plan) string {
	camp := e.newCampaign(plan)
	_, err := e.m.PrepareTrigger(context.Background(), camp, e.cardID, uuid.NewString(), 0)
	must(e.t, err)
	return camp
}

func (e *env) lastSession(t *testing.T, camp string) SessionRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		recs, err := e.m.Store().Sessions(context.Background(), SessionFilter{CampaignID: camp, Limit: 1})
		must(t, err)
		if len(recs) == 1 && recs[0].FinishedAt != nil {
			return recs[0]
		}
		if time.Now().After(deadline) {
			all, _ := e.m.Store().Sessions(context.Background(), SessionFilter{CardID: e.cardID, Limit: 5})
			for _, r := range all {
				t.Logf("card session %s campaign %v status %s error %v", r.ID, deref(r.CampaignID), r.Status, deref(r.Error))
			}
			t.Fatalf("no finished session for campaign %s", camp)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func labIdentity() string {
	eid, _ := scp81.EIDFromDigits(labEID)
	return scp81.SGP02Identity{EID: eid, SDAID: labISD, KID: 1, KVN: 0x40}.String()
}

// pipeCard plays the card's HTTP over a TLS client process's stdin/stdout.
type pipeCard struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	log *lockedBuf
}

func startPipe(t *testing.T, name string, args ...string) *pipeCard {
	t.Helper()
	cmd := exec.Command(name, args...)
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	logs := &lockedBuf{}
	cmd.Stderr = logs
	must(t, cmd.Start())
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return &pipeCard{cmd: cmd, in: in, out: bufio.NewReader(out), log: logs}
}

func (p *pipeCard) post(uri string, hdr map[string]string, body []byte) (*http.Response, []byte, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: ras.lab\r\nX-Admin-Protocol: %s\r\n", uri, scp81.ProtocolValue)
	for k, v := range hdr {
		fmt.Fprintf(&b, "%s: %s\r\n", k, v)
	}
	if len(body) > 0 {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(p.in, b.String()+string(body)); err != nil {
		return nil, nil, err
	}
	type res struct {
		r    *http.Response
		body []byte
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		r, err := http.ReadResponse(p.out, nil)
		if err != nil {
			ch <- res{err: err}
			return
		}
		body, err := io.ReadAll(r.Body)
		ch <- res{r, body, err}
	}()
	select {
	case x := <-ch:
		return x.r, x.body, x.err
	case <-time.After(15 * time.Second):
		return nil, nil, fmt.Errorf("no response; client log:\n%s", p.log.String())
	}
}

// runSession plays a two-script session (GET DATA, then RFM READ BINARY)
// through the client process and checks the record.
func runSession(t *testing.T, e *env, p *pipeCard, camp, cipher string, mfl int) {
	t.Helper()
	uri, ct := "/scp81/admin", ""
	for i := 0; ; i++ {
		var hdr map[string]string
		var body []byte
		if i > 0 {
			hdr, body = results(scp81.ResponseContentType(ct), expanded.RAPDU{SW: 0x9000})
		}
		r, rb, err := p.post(uri, hdr, body)
		if err != nil {
			t.Fatalf("POST %d: %v", i, err)
		}
		if r.StatusCode == http.StatusNoContent {
			break
		}
		if r.StatusCode != http.StatusOK || len(rb) == 0 || i > 3 {
			t.Fatalf("POST %d: %d %X", i, r.StatusCode, rb)
		}
		uri, ct = r.Header.Get("X-Admin-Next-URI"), r.Header.Get("Content-Type")
	}
	_ = p.in.Close()
	rec := e.lastSession(t, camp)
	if rec.Cipher == nil || *rec.Cipher != cipher || rec.TLSVersion == nil || *rec.TLSVersion != "TLSv1.2" {
		t.Errorf("session cipher %v version %v, want %s TLSv1.2", deref(rec.Cipher), deref(rec.TLSVersion), cipher)
	}
	if rec.KVN == nil || *rec.KVN != 0x40 || rec.KID == nil || *rec.KID != 1 {
		t.Errorf("session key %v/%v, want KVN 64 KID 1", rec.KVN, rec.KID)
	}
	if got := 0; rec.MaxFragment != nil {
		got = *rec.MaxFragment
		if got != mfl {
			t.Errorf("max fragment length %d, want %d", got, mfl)
		}
	} else if mfl != 0 {
		t.Errorf("max fragment length not recorded, want %d", mfl)
	}
	t.Logf("session %s: %s, %s, MFL %v, %d steps", rec.ID, rec.Status, deref(rec.Cipher), rec.MaxFragment, len(rec.Steps))
}

func deref(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// run executes a one-shot client; returns combined output and exit error.
func run(t *testing.T, stdin string, name string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func opensslArgs(addr, identity, psk string, extra ...string) []string {
	return append([]string{"s_client", "-connect", addr, "-psk_identity", identity, "-psk", psk, "-nocommands"}, extra...)
}

// desMethod makes the card's PSK a derived one by examples/text-des3.js (its
// identity is text, as the TLS clients want it) and returns the identity, the
// master key and the PSK as the openssl command computes it.
func desMethod(t *testing.T, e *env, openssl string) (identity, psk string) {
	t.Helper()
	ctx := context.Background()
	s := derive.NewService(e.db, e.m.store.keys, nil, zap.NewNop())
	src, err := os.ReadFile("../derive/examples/text-des3.js")
	must(t, err)
	vec, err := os.ReadFile("../derive/examples/text-des3.json")
	must(t, err)
	vs, err := derive.ParseVectors(string(vec))
	must(t, err)
	m, err := s.CreateMethod(ctx, "text-des3-"+e.cardID[:8], "", &derive.Draft{Source: string(src), Vectors: vs}, "test")
	must(t, err)
	if res, ok, err := s.Activate(ctx, m.ID, 1); err != nil || !ok {
		t.Fatal(res, err)
	}
	master := make([]byte, 16)
	_, _ = rand.Read(master)
	kcv, err := keystore.KCV(keystore.KCVDESZero, master)
	must(t, err)
	label := "DES-" + e.cardID[:8]
	_, err = s.AddMasterKey(ctx, derive.NewMasterKey{Label: label, Algorithm: derive.AlgDES, Provider: derive.ProviderSoftware,
		Value: bytes.Clone(master), KCV: kcv}, "test")
	must(t, err)
	const imsi = "001010123456789"
	must(t, e.db.Exec(`UPDATE cards SET imsi = ? WHERE id = ?`, imsi, e.cardID).Error)
	identity = label + "/" + imsi
	must(t, e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque", OpaqueIdentity: []byte(identity),
		KVN: 0x40, PSKKID: 1, PSKSource: keystore.PSKDerived, PSKMethod: m.Name, PSKMasterKeys: []string{label}}))
	block := mustHex(imsi + "f")
	for i := range 8 {
		block = append(block, block[i]^0xFF)
	}
	cmd := exec.Command(openssl, "enc", "-des-ede", "-K", hex.EncodeToString(master), "-nopad")
	cmd.Stdin = bytes.NewReader(block)
	out, err := cmd.Output()
	if err != nil || len(out) != 16 {
		t.Fatalf("openssl enc: %v, %d bytes", err, len(out))
	}
	neverLogged = append(neverLogged, out, master)
	return identity, hex.EncodeToString(out)
}

// A card whose PSK the server does not have but computes: full TLS 1.2 PSK
// handshakes and sessions through scp81-tlsd.
func TestInteropDerivedPSK(t *testing.T) {
	openssl := requireTool(t, "OPENSSL", "openssl")
	gnutls := requireTool(t, "GNUTLS_CLI", "gnutls-cli")
	python := requireTool(t, "SCP81_PYTHON", "python3.13")
	e, addr, _ := labEnv(t)
	stored, storedPSK := labIdentity(), hex.EncodeToString(labPSK40)
	timing := func(name, identity, psk string) {
		out, err := run(t, "", python, filepath.Join("..", "..", "cmd", "scp81-tlsd", "interop", "handshake_time.py"),
			"--connect", addr, "--identity", identity, "--psk", psk, "--count", envOrDefault("SCP81_HANDSHAKES", "300"))
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		t.Logf("TLS handshakes, %s PSK: %s", name, strings.TrimSpace(out))
	}
	timing("stored", stored, storedPSK)

	ident, psk := desMethod(t, e, openssl)
	host, port, _ := net.SplitHostPort(addr)
	for _, cipher := range []string{"PSK-AES128-CBC-SHA256", "PSK-AES128-GCM-SHA256"} {
		t.Run("openssl/"+cipher, func(t *testing.T) {
			camp := e.arm(twoStepPlan(t))
			p := startPipe(t, openssl, opensslArgs(addr, ident, psk, "-tls1_2", "-cipher", cipher, "-maxfraglen", "512", "-quiet")...)
			runSession(t, e, p, camp, cipher, 512)
		})
	}
	t.Run("gnutls", func(t *testing.T) {
		camp := e.arm(twoStepPlan(t))
		p := startPipe(t, gnutls, "--pskusername", ident, "--pskkey", psk, "--port", port, "--logfile", "/dev/null",
			"--priority", "NONE:+VERS-TLS1.2:+PSK:+COMP-NULL:+SIGN-ALL:+AES-128-GCM:+AEAD", host)
		runSession(t, e, p, camp, "PSK-AES128-GCM-SHA256", 0)
	})
	t.Run("wrong-psk", func(t *testing.T) {
		out, err := run(t, "", openssl, opensslArgs(addr, ident, hex.EncodeToString(wrongPSK), "-tls1_2")...)
		if err == nil || (!strings.Contains(out, "decrypt error") && !strings.Contains(out, "bad record mac")) {
			t.Fatalf("wrong PSK: err %v\n%s", err, out)
		}
	})
	t.Run("unregistered-identity", func(t *testing.T) {
		// Well formed, with a label that exists: still unknown.
		id := ident[:len(ident)-1] + "0"
		out, err := run(t, "", openssl, opensslArgs(addr, id, psk, "-tls1_2")...)
		if err == nil || !strings.Contains(out, "SSL alert number 115") {
			t.Fatalf("err %v\n%s", err, out)
		}
	})
	timing("derived", ident, psk)
}

func TestInterop(t *testing.T) {
	openssl := requireTool(t, "OPENSSL", "openssl")
	gnutls := requireTool(t, "GNUTLS_CLI", "gnutls-cli")
	mbed := requireTool(t, "MBEDTLS_SSL_CLIENT2", "")
	python := requireTool(t, "SCP81_PYTHON", "python3.13")
	e, addr, nullAddr := labEnv(t)
	ident, psk := labIdentity(), hex.EncodeToString(labPSK40)
	host, port, _ := net.SplitHostPort(addr)

	for _, c := range []struct{ name, cipher string }{{"cbc", "PSK-AES128-CBC-SHA256"}, {"gcm", "PSK-AES128-GCM-SHA256"}} {
		t.Run("openssl/"+c.name+"/mfl512", func(t *testing.T) {
			camp := e.arm(twoStepPlan(t))
			p := startPipe(t, openssl, opensslArgs(addr, ident, psk, "-tls1_2", "-cipher", c.cipher, "-maxfraglen", "512", "-quiet")...)
			runSession(t, e, p, camp, c.cipher, 512)
		})
		t.Run("gnutls/"+c.name, func(t *testing.T) {
			camp := e.arm(twoStepPlan(t))
			suite := map[string]string{"cbc": "+AES-128-CBC:+SHA256", "gcm": "+AES-128-GCM:+AEAD"}[c.name]
			p := startPipe(t, gnutls, "--pskusername", ident, "--pskkey", psk, "--port", port, "--logfile", "/dev/null",
				"--priority", "NONE:+VERS-TLS1.2:+PSK:+COMP-NULL:+SIGN-ALL:"+suite, host)
			runSession(t, e, p, camp, c.cipher, 0)
		})
		t.Run("mbedtls/"+c.name+"/mfl512", func(t *testing.T) {
			e.arm(twoStepPlan(t))
			suite := map[string]string{"cbc": "TLS-PSK-WITH-AES-128-CBC-SHA256", "gcm": "TLS-PSK-WITH-AES-128-GCM-SHA256"}[c.name]
			out, err := run(t, "", mbed, "server_addr="+host, "server_port="+port, "psk="+psk, "psk_identity="+ident,
				"force_ciphersuite="+suite, "force_version=tls12", "max_frag_len=512", "tickets=0", "renegotiation=0",
				"request_page=/scp81/admin", "auth_mode=none")
			// ssl_client2 sends a GET: the handshake, record layer and relay are
			// what is tested; the admin server answers 405.
			if err != nil || !strings.Contains(out, "Ciphersuite is "+suite) || !strings.Contains(out, "405 Method Not Allowed") {
				t.Fatalf("ssl_client2: %v\n%s", err, out)
			}
			if !strings.Contains(out, "Maximum incoming record payload length is 512") {
				t.Errorf("MFL 512 not negotiated:\n%s", out)
			}
		})
	}

	t.Run("unknown-identity", func(t *testing.T) {
		for _, id := range []string{"card-not-provisioned", strings.Repeat("Z", 128), labIdentity()[:len(labIdentity())-2] + "41"} {
			out, err := run(t, "", openssl, opensslArgs(addr, id, psk, "-tls1_2")...)
			// Alert 115 unknown_psk_identity (RFC 4279 2).
			if err == nil || !strings.Contains(out, "SSL alert number 115") {
				t.Errorf("identity %q: err %v\n%s", id, err, out)
			}
		}
	})
	t.Run("wrong-psk", func(t *testing.T) {
		camp := e.arm(twoStepPlan(t))
		out, err := run(t, "", openssl, opensslArgs(addr, ident, hex.EncodeToString(wrongPSK), "-tls1_2")...)
		if err == nil || (!strings.Contains(out, "decrypt error") && !strings.Contains(out, "bad record mac")) {
			t.Fatalf("wrong PSK: err %v\n%s", err, out)
		}
		// A failed handshake is telemetry only (an unauthenticated peer must
		// not end the card's session): the session stays pending.
		if rec := e.lastSessionOrPending(t, camp); rec != "still pending" {
			t.Errorf("session after a wrong PSK: %s", rec)
		}
	})
	t.Run("tls1.1-refused", func(t *testing.T) {
		out, err := run(t, "", openssl, opensslArgs(addr, ident, psk, "-tls1_1", "-cipher", "PSK-AES128-CBC-SHA:@SECLEVEL=0")...)
		if err == nil || !strings.Contains(out, "alert protocol version") {
			t.Fatalf("TLS 1.1: err %v\n%s", err, out)
		}
	})
	t.Run("null-refused", func(t *testing.T) {
		out, err := run(t, "", openssl, opensslArgs(addr, ident, psk, "-tls1_2", "-cipher", "PSK-NULL-SHA256:@SECLEVEL=0")...)
		if err == nil || !strings.Contains(out, "handshake failure") {
			t.Fatalf("NULL suite: err %v\n%s", err, out)
		}
	})
	t.Run("null-with-lab-flag", func(t *testing.T) {
		camp := e.arm(twoStepPlan(t))
		p := startPipe(t, openssl, opensslArgs(nullAddr, ident, psk, "-tls1_2", "-cipher", "PSK-NULL-SHA256:@SECLEVEL=0", "-quiet")...)
		runSession(t, e, p, camp, "PSK-NULL-SHA256", 0)
	})
	t.Run("no-resumption", func(t *testing.T) {
		// OpenSSL: no session ID in the ServerHello and no ticket, so there
		// is nothing to resume (s_client cannot even save the session).
		e.arm(twoStepPlan(t))
		out, err := run(t, "", openssl, opensslArgs(addr, ident, psk, "-tls1_2")...)
		if err != nil || !strings.Contains(out, "Session-ID: \n") || strings.Contains(out, "TLS session ticket:") || !strings.Contains(out, "New, ") {
			t.Fatalf("session: err %v\n%s", err, out)
		}
		// GnuTLS offers resumption on a reconnect (-r): it must not happen.
		e.arm(twoStepPlan(t))
		out, err = run(t, "", gnutls, "-r", "--pskusername", ident, "--pskkey", psk, "--port", port,
			"--priority", "NONE:+VERS-TLS1.2:+PSK:+COMP-NULL:+SIGN-ALL:+AES-128-GCM:+AEAD", host)
		// Both handshakes are full PSK handshakes (the identity goes out in
		// ClientKeyExchange twice); a resumed one would skip it.
		if err != nil || strings.Count(out, "PSK authentication. Connected as") != 2 || strings.Contains(strings.ToLower(out), "this is a resumed session") {
			t.Fatalf("gnutls -r: err %v\n%s", err, out)
		}
	})
	t.Run("renegotiation-refused", func(t *testing.T) {
		e.arm(twoStepPlan(t))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, openssl, "s_client", "-connect", addr, "-psk_identity", ident, "-psk", psk, "-tls1_2")
		pr, pw := io.Pipe()
		cmd.Stdin = pr
		var out lockedBuf
		cmd.Stdout, cmd.Stderr = &out, &out
		must(t, cmd.Start())
		time.Sleep(time.Second)
		_, _ = io.WriteString(pw, "R\n")
		time.Sleep(time.Second)
		_ = pw.Close()
		_ = cmd.Wait()
		if !strings.Contains(out.String(), "RENEGOTIATING") || strings.Contains(out.String(), "Reused") {
			t.Fatalf("renegotiation:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "no renegotiation") && !strings.Contains(out.String(), "alert") {
			t.Errorf("renegotiation was not refused:\n%s", out.String())
		}
	})

	t.Run("tls-failure-ends-session", func(t *testing.T) {
		// A fatal TLS error after authentication (here a record with a bad
		// GCM tag) ends the session: no resume window (Amendment B 3.3.1,
		// 3.3.4), unlike a dropped connection.
		camp := e.arm(twoStepPlan(t))
		out, err := run(t, "", python, filepath.Join("..", "..", "cmd", "scp81-tlsd", "interop", "corrupt_record.py"),
			"--connect", addr, "--identity", ident, "--psk", psk)
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			e.ev.mu.Lock()
			for _, ev := range e.ev.events {
				if ev.Type == EventSessionFinished && ev.CampaignID == camp {
					e.ev.mu.Unlock()
					if ev.SessionOK || !ev.Retryable || !strings.Contains(ev.Detail, "TLS connection failed (") {
						t.Fatalf("%+v", ev)
					}
					t.Logf("%s; session ended: %s", strings.TrimSpace(out), ev.Detail)
					return
				}
			}
			e.ev.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("the session did not end on the TLS failure (resume window %s)\n%s", e.m.cfg.ResumeWindow, out)
	})

	scenarios := []struct {
		ref string
		psk string
	}{
		{"g4:amdB_a1_nominal", ""}, {"g4:amdB_a1_nominal_chunked", ""}, {"g4:amdB_a2_targeted_application", ""},
		{"g4:amdB_a3_security_error", ""}, {"g4:unknown_application", ""}, {"g4:amdB_a4_resume_request", ""},
		{"g4:sgp11_https_session_chunked", ""}, {"g4:two_command_sessions", ""}, {"g4:rfm_content_types", ""},
		{"g6:drop_after_complete_script", ""}, {"g6:drop_mid_script", ""}, {"g6:drop_mid_response", ""},
		{"g6:drop_mid_script_in_headers", ""}, {"g6:drop_mid_response_in_headers", ""},
		{"g6:drop_before_first_response", ""}, {"g6:tls_failure_no_retry", hex.EncodeToString(wrongPSK)},
		{"g8:ras_rejects_unexpected_uri", ""},
	}
	driver := filepath.Join("..", "..", "cmd", "scp81-tlsd", "interop", "replay_adaptive.py")
	for _, sc := range scenarios {
		t.Run("replay/"+sc.ref, func(t *testing.T) {
			if plan := scenarioPlan(t, sc.ref); plan != nil {
				e.arm(plan)
			} else {
				e.m.Release("", e.cardID)
				e.dropPending()
			}
			args := []string{driver, "--connect", addr, "--scenario", sc.ref}
			if sc.psk != "" {
				args = append(args, "--psk", sc.psk)
			}
			out, err := run(t, "", python, args...)
			if err != nil {
				t.Fatalf("%s: %v\n%s", sc.ref, err, out)
			}
			t.Logf("%s: PASS", sc.ref)
		})
	}
}

// dropPending removes the card's pending trigger and open session, so the
// card arrives with nothing to do.
func (e *env) dropPending() {
	e.m.mu.Lock()
	e.m.waiting.drop(e.cardID)
	s := e.m.sessions[e.cardID]
	delete(e.m.sessions, e.cardID)
	e.m.mu.Unlock()
	if s != nil {
		s.abandon("interop: reset")
	}
}

// lastSessionOrPending: the status of the campaign's session, or "failed"
// once the pending trigger was failed by the handshake report.
func (e *env) lastSessionOrPending(t *testing.T, camp string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.ev.mu.Lock()
		for _, ev := range e.ev.events {
			if ev.Type == "card.session_finished" && ev.CampaignID == camp {
				e.ev.mu.Unlock()
				return "failed"
			}
		}
		e.ev.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	return "still pending"
}

// scenarioPlan: the scripts the vector's RAS sends (200 responses with a
// body), as a plan; nil when the RAS sends none.
func scenarioPlan(t *testing.T, ref string) *Plan {
	t.Helper()
	group, name, _ := strings.Cut(ref, ":")
	file := map[string]string{"g4": "g4_http.json", "g6": "g6_resume.json", "g8": "g8_negative.json"}[group]
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "scp81", file))
	must(t, err)
	var doc struct {
		Scenarios []struct {
			Name  string `json:"name"`
			Steps []struct {
				From, Kind, Text, Body string
			} `json:"steps"`
		} `json:"scenarios"`
	}
	must(t, json.Unmarshal(raw, &doc))
	for _, s := range doc.Scenarios {
		if s.Name != name {
			continue
		}
		var p Plan
		seen := map[string]bool{}
		for _, st := range s.Steps {
			if st.From != "ras" || st.Body == "" || !strings.HasPrefix(st.Text, "HTTP/1.1 200") {
				continue
			}
			// G6: a script the RAS resends after a drop is the same step.
			if group == "g6" && seen[st.Body+targetOf(st.Text)] {
				continue
			}
			seen[st.Body+targetOf(st.Text)] = true
			kind := KindRAM
			if strings.Contains(st.Text, scp81.ContentTypeRFM) {
				kind = KindRFM
			}
			p.Steps = append(p.Steps, Step{Name: fmt.Sprintf("vector %d", len(p.Steps)+1), Kind: kind, Target: targetOf(st.Text), ScriptHex: strings.ToLower(st.Body)})
		}
		if len(p.Steps) == 0 {
			return nil
		}
		must(t, p.Validate())
		return &p
	}
	t.Fatalf("scenario %s not found", ref)
	return nil
}

func targetOf(text string) string {
	for _, l := range strings.Split(text, "\r\n") {
		if v, ok := strings.CutPrefix(l, "X-Admin-Targeted-Application: "); ok {
			return v
		}
	}
	return ""
}

// More cards at once than scp81-tlsd takes wait for their turn, none is refused.
func TestInteropManyAtOnce(t *testing.T) {
	e := newEnvEID(t, twoStepPlan(t), labEID)
	addr := envOrDefault("SCP81_INTEROP_FEW_ADDR", "127.0.0.1:18445")
	startTLSD(t, e, addr, "--max-conns", "2")
	var conns []net.Conn
	for range 50 {
		c, err := net.Dial("tcp", addr)
		must(t, err)
		conns = append(conns, c)
	}
	end := time.Now().Add(time.Second)
	for i, c := range conns {
		_ = c.SetReadDeadline(end)
		var closed net.Error
		if _, err := c.Read(make([]byte, 1)); !errors.As(err, &closed) || !closed.Timeout() {
			t.Fatalf("card %d was turned away: %v", i, err)
		}
	}
	for _, c := range conns {
		must(t, c.Close())
	}
	openssl := requireTool(t, "OPENSSL", "openssl")
	e.arm(twoStepPlan(t))
	out, _ := run(t, "", openssl, opensslArgs(addr, string(e.identity(0x40)), hex.EncodeToString(labPSK40), "-tls1_2")...)
	if !strings.Contains(out, "Cipher is ") || strings.Contains(out, "Cipher is (NONE)") {
		t.Fatalf("no handshake after the others have gone:\n%s", out)
	}
}
