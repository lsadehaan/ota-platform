package scp81

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
	"ota-platform/pkg/expanded"
	"ota-platform/pkg/globalplatform"
	"ota-platform/pkg/scp81"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

// Lab test keys (telco-lab lab.yaml, scp81 section; public test vectors).
var (
	labPSK40 = mustHex("7e24067817fae0d743d6ce1f32539163")
	labDEK40 = mustHex("7691be035e5020a8ac6e618529f9a0dc")
	labPSK41 = mustHex("1894d83c1fbf38279276b70f8f026116")
	labEID   = "89999010000000000000000000000999"
	labISD   = mustHex("A000000151000000")
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		panic(err)
	}
	return b
}

type recorder struct {
	mu     sync.Mutex
	events []pipeline.CardEvent
}

func (r *recorder) Publish(_ context.Context, _ string, msg interface{}) (*pipeline.PublishFuture, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, msg.(pipeline.CardEvent))
	return nil, nil
}

func (r *recorder) wait(t *testing.T, typ string) pipeline.CardEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		for _, e := range r.events {
			if e.Type == typ {
				r.mu.Unlock()
				return e
			}
		}
		r.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s event", typ)
	return pipeline.CardEvent{}
}

type env struct {
	t      *testing.T
	db     *gorm.DB
	m      *Manager
	ev     *recorder
	dir    string
	cardID string
	campID string
	eid    string
}

var cardSeq int

func newEnv(t *testing.T, plan *Plan) *env {
	t.Helper()
	return newEnvEID(t, plan, fmt.Sprintf("8999901000000000000%013d", time.Now().UnixNano()%1e13))
}

// newEnvEID: a card with SGP.02 identity for eid, key set 40, a running
// campaign with plan, and the manager serving its sockets.
func newEnvEID(t *testing.T, plan *Plan, eid string) *env {
	t.Helper()
	db := testdb.DB(t)
	dir, err := os.MkdirTemp("", "scp81")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cardSeq++
	n := fmt.Sprintf("%d%03d", time.Now().UnixNano()%1e9, cardSeq)
	var profileID, cardID, campID string
	must(t, db.Raw(`INSERT INTO profiles (name) VALUES (?) RETURNING id::text`, "scp81-"+n).Scan(&profileID).Error)
	must(t, db.Raw(`INSERT INTO cards (iccid, imsi, msisdn, profile_id) VALUES (?, ?, ?, ?) RETURNING id::text`,
		"8999"+n, "00101"+n, "999"+n, profileID).Scan(&cardID).Error)
	tp, _ := json.Marshal(map[string]any{"scp81": plan})
	must(t, db.Raw(`INSERT INTO campaigns (name, campaign_type, status, template_params) VALUES (?, 'scp81', 'running', ?) RETURNING id::text`,
		"scp81-"+n, tp).Scan(&campID).Error)
	ev := &recorder{}
	cfg := &Config{SocketDir: dir, SidecarUID: -1, AdminPath: "/scp81/admin", BearerType: 3, BufferSize: 1400,
		SessionTimeout: 30 * time.Second, ResumeWindow: time.Second, MaxSessions: 8, SendAgentID: true}
	ks := keystore.NewStore(db, testWrapper(t), nil)
	m := NewManager(cfg, db, ks, keystore.NewSoftwarePSKStore(keystore.Config{}, ks, zap.NewNop()), ev, testLogger(t))
	st := m.Store()
	ctx := context.Background()
	must(t, st.PutCardSettings(ctx, cardID, CardSettings{SDAID: labISD, EID: eid, IdentityFormat: "sgp02", KVN: 0x40, PSKKID: 1}))
	must(t, st.PutKeyset(ctx, cardID, 0x40, "active", labKeyset(labPSK40, labDEK40)))
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = m.Run(runCtx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(filepath.Join(dir, "admin.sock")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return &env{t: t, db: db, m: m, ev: ev, dir: dir, cardID: cardID, campID: campID, eid: eid}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) identity(kvn byte) []byte {
	eid, _ := scp81.EIDFromDigits(e.eid)
	return []byte(scp81.SGP02Identity{EID: eid, SDAID: labISD, KID: 1, KVN: kvn}.String())
}

// trigger plays the executor: the card's trigger and a pending session.
func (e *env) trigger(msgID string) []byte {
	b, err := e.m.PrepareTrigger(context.Background(), e.campID, e.cardID, msgID, 0)
	must(e.t, err)
	return b
}

// keyReq plays the terminator's PSK callback.
func (e *env) keyReq(line string) string {
	c, err := net.Dial("unix", filepath.Join(e.dir, "key.sock"))
	must(e.t, err)
	defer func() { _ = c.Close() }()
	_, _ = io.WriteString(c, line)
	r, _ := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(r)
}

func (e *env) handshake(identity []byte) (ticket string, psk []byte) {
	r := e.keyReq("PSK " + hex.EncodeToString(identity) + "\n")
	f := strings.Fields(r)
	if len(f) != 3 || f[0] != "OK" {
		e.t.Fatalf("key service: %q", r)
	}
	return f[1], mustHex(f[2])
}

// card is one TLS connection as seen behind the terminator.
type card struct {
	t  *testing.T
	c  net.Conn
	br *bufio.Reader
}

func (e *env) connect(ticket string) *card {
	c, err := net.Dial("unix", filepath.Join(e.dir, "admin.sock"))
	must(e.t, err)
	_, err = fmt.Fprintf(c, "SCP81/1 %s PSK-AES128-GCM-SHA256 TLSv1.2 127.0.10.60:40000 512\r\n", ticket)
	must(e.t, err)
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	e.t.Cleanup(func() { _ = c.Close() })
	return &card{t: e.t, c: c, br: bufio.NewReader(c)}
}

type reply struct {
	status int
	raw    string // status line and headers as sent
	header http.Header
	body   []byte
	chunk  bool
	close  bool
}

func (c *card) post(uri string, hdr map[string]string, body []byte) (*reply, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "POST %s HTTP/1.1\r\nHost: ras.lab\r\nX-Admin-From: //se-id/eid/%s;//aa-id/aid/A000000151/000000\r\n", uri, labEID)
	if _, ok := hdr["X-Admin-Protocol"]; !ok {
		b.WriteString("X-Admin-Protocol: globalplatform-remote-admin/1.0\r\n")
	}
	for k, v := range hdr {
		if v != "" {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n", len(body))
	if _, err := io.WriteString(c.c, b.String()+string(body)); err != nil {
		return nil, err
	}
	var raw bytes.Buffer
	resp, err := http.ReadResponse(bufio.NewReader(io.TeeReader(c.br, &raw)), nil)
	if err != nil {
		return nil, err
	}
	rb, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	head := raw.String()
	if i := strings.Index(head, "\r\n\r\n"); i >= 0 {
		head = head[:i]
	}
	return &reply{status: resp.StatusCode, raw: head, header: resp.Header, body: rb,
		chunk: len(resp.TransferEncoding) > 0 && resp.TransferEncoding[0] == "chunked", close: resp.Close}, nil
}

func (c *card) mustPost(uri string, hdr map[string]string, body []byte) *reply {
	c.t.Helper()
	r, err := c.post(uri, hdr, body)
	must(c.t, err)
	return r
}

func results(ct string, rapdus ...expanded.RAPDU) (map[string]string, []byte) {
	return map[string]string{"Content-Type": ct, "X-Admin-Script-Status": "ok"},
		expanded.EncodeResponse(&expanded.Response{Coding: expanded.Indefinite, RAPDUs: rapdus})
}

func twoStepPlan(t *testing.T) *Plan {
	p1, _, err := BuildPlan("scp81_get_data", map[string]any{"tag": "00E0"}, nil)
	must(t, err)
	p2, _, err := BuildPlan("scp81_rfm_read_file", map[string]any{"fid": "6F07", "length": 9.0}, mustHex("A0000000871002FF33FF018900000100"))
	must(t, err)
	return &Plan{Steps: append(p1.Steps, p2.Steps...)}
}

func TestTriggerCarriesIdentityAndEndpoint(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.m.cfg.Endpoint = Endpoint{IP: mustAddr("127.0.10.61"), Port: 8443, Host: "ras.lab"}
	pt, err := scp81.ParseTrigger(e.trigger("00000000-0000-0000-0000-000000000001"))
	must(t, err)
	if !bytes.Equal(pt.Security.Identity, e.identity(0x40)) || pt.Security.KVN != 0x40 || pt.Security.KID != 1 {
		t.Fatalf("security %+v", pt.Security)
	}
	if pt.HTTP.URI != "/scp81/admin" || pt.HTTP.Host != "ras.lab" || !strings.HasPrefix(pt.HTTP.AgentID, "//se-id/eid/"+e.eid) {
		t.Fatalf("http %+v", pt.HTTP)
	}
	if !bytes.Contains(pt.RawConnection, mustHex("3E05217F000A3D")) || !bytes.Contains(pt.RawConnection, mustHex("3C030220FB")) {
		t.Fatalf("connection % X", pt.RawConnection)
	}
	// A card endpoint overrides the deployment default.
	must(t, e.m.store.PutCardSettings(context.Background(), e.cardID, CardSettings{SDAID: labISD, EID: e.eid, IdentityFormat: "sgp02",
		KVN: 0x40, PSKKID: 1, ConnectIP: mustAddr("10.13.13.5"), ConnectPort: 443}))
	pt, err = scp81.ParseTrigger(e.trigger("00000000-0000-0000-0000-000000000002"))
	must(t, err)
	if !bytes.Contains(pt.RawConnection, mustHex("3E05210A0D0D05")) || !bytes.Contains(pt.RawConnection, mustHex("3C030201BB")) {
		t.Fatalf("connection % X", pt.RawConnection)
	}
}

func TestFullSession(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	const msg = "11111111-1111-1111-1111-111111111111"
	e.trigger(msg)
	// Lower-case hex identity: SGP.02 identities match case-insensitively.
	tk, psk := e.handshake(bytes.ToLower(e.identity(0x40)))
	if !bytes.Equal(psk, labPSK40) {
		t.Fatal("wrong PSK")
	}
	c := e.connect(tk)
	r := c.mustPost("/scp81/admin", nil, nil)
	if r.status != 200 || !r.chunk {
		t.Fatalf("first reply %d chunked=%v", r.status, r.chunk)
	}
	if !strings.Contains(r.raw, "\r\nX-Admin-Next-URI: /scp81/admin/") || !strings.Contains(r.raw, "\r\nContent-Type: "+scp81.ContentTypeRAM) {
		t.Fatalf("headers not spelled as Amendment B:\n%s", r.raw)
	}
	if !bytes.Equal(r.body, mustHex("AE80 220580CA00E000 0000")) {
		t.Fatalf("script %X", r.body)
	}
	if ev := e.ev.wait(t, EventSessionStarted); ev.MsgID != msg || ev.CardID != e.cardID {
		t.Fatalf("started %+v", ev)
	}
	next := r.header.Get("X-Admin-Next-URI")
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: mustHex("E012C00401400188"), SW: 0x9000})
	r = c.mustPost(next, h, b)
	if r.status != 200 || r.header.Get("X-Admin-Targeted-Application") != "//aid/A000000087/1002FF33FF018900000100" ||
		r.header.Get("Content-Type") != scp81.ContentTypeRFM {
		t.Fatalf("second reply %d %v", r.status, r.header)
	}
	next2 := r.header.Get("X-Admin-Next-URI")
	if next2 == next {
		t.Fatal("Next-URI reused")
	}
	h, b = results(scp81.ContentTypeRFMResp, expanded.RAPDU{SW: 0x9000}, expanded.RAPDU{Data: mustHex("080910101032547698"), SW: 0x9000})
	r = c.mustPost(next2, h, b)
	if r.status != 204 || len(r.body) != 0 || r.header.Get("X-Admin-Next-URI") != "" {
		t.Fatalf("end %d %v %X", r.status, r.header, r.body)
	}
	ev := e.ev.wait(t, EventSessionFinished)
	if !ev.SessionOK || ev.MsgID != msg {
		t.Fatalf("finished %+v", ev)
	}
	recs, err := e.m.store.Sessions(context.Background(), SessionFilter{CardID: e.cardID})
	must(t, err)
	if len(recs) != 1 || recs[0].Status != "completed" || *recs[0].MaxFragment != 512 || *recs[0].KVN != 0x40 {
		t.Fatalf("records %+v", recs)
	}
	var steps []StepResult
	must(t, json.Unmarshal(recs[0].Steps, &steps))
	if len(steps) != 2 || steps[1].Commands[1].Data != "080910101032547698" {
		t.Fatalf("steps %+v", steps)
	}
}

func TestUnknownIdentityAndTickets(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	if r := e.keyReq("PSK " + hex.EncodeToString([]byte("nobody")) + "\n"); r != "NO" {
		t.Fatalf("unknown identity: %q", r)
	}
	// Retired key set: identity of KVN 41 is unknown until it exists.
	if r := e.keyReq("PSK " + hex.EncodeToString(e.identity(0x41)) + "\n"); r != "NO" {
		t.Fatalf("KVN 41: %q", r)
	}
	if r := e.keyReq("PSK zz\n"); r != "NO" {
		t.Fatalf("bad hex: %q", r)
	}
	e.trigger("22222222-2222-2222-2222-222222222222")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	if r := c.mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
	// The same ticket again: the admin socket closes the connection.
	c2 := e.connect(tk)
	if _, err := c2.post("/scp81/admin", nil, nil); err == nil {
		t.Fatal("reused ticket accepted")
	}
	// An invented ticket as well.
	c3 := e.connect(strings.Repeat("ab", 16))
	if _, err := c3.post("/scp81/admin", nil, nil); err == nil {
		t.Fatal("invented ticket accepted")
	}
}

func TestOneSessionPerCard(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("33333333-3333-3333-3333-333333333333")
	tk1, _ := e.handshake(e.identity(0x40))
	tk2, _ := e.handshake(e.identity(0x40))
	c1 := e.connect(tk1)
	if r := c1.mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatal(r.status)
	}
	if r := e.connect(tk2).mustPost("/scp81/admin", nil, nil); r.status != http.StatusConflict {
		t.Fatalf("second connection: %d", r.status)
	}
}

func TestResumeReplaysAndContinues(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("44444444-4444-4444-4444-444444444444")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	first := c.mustPost("/scp81/admin", nil, nil)
	next := first.header.Get("X-Admin-Next-URI")
	_ = c.c.Close() // the card lost the response

	// New TLS connection, X-Admin-Resume: the card repeats its last request.
	tk, _ = e.handshake(e.identity(0x40))
	c = e.connect(tk)
	r := c.mustPost("/scp81/admin", map[string]string{"X-Admin-Resume": "true"}, nil)
	if r.status != 200 || r.header.Get("X-Admin-Next-URI") != next || !bytes.Equal(r.body, first.body) {
		t.Fatalf("replay %d %v", r.status, r.header)
	}
	// The same request again without resume is a protocol error.
	if r := c.mustPost("/scp81/admin", nil, nil); r.status != 400 {
		t.Fatalf("repeat without resume: %d", r.status)
	}
	ev := e.ev.wait(t, EventSessionFinished)
	if ev.SessionOK || ev.Retryable || !strings.Contains(ev.Detail, "without X-Admin-Resume") {
		t.Fatalf("finished %+v", ev)
	}
}

func TestResumeWithResults(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("55555555-5555-5555-5555-555555555555")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	next := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	_ = c.c.Close()
	// The card got the whole script, ran it and posts the results with resume.
	tk, _ = e.handshake(e.identity(0x40))
	c = e.connect(tk)
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{SW: 0x9000})
	h["X-Admin-Resume"] = "true"
	if r := c.mustPost(next, h, b); r.status != 200 || r.header.Get("Content-Type") != scp81.ContentTypeRFM {
		t.Fatalf("%d %v", r.status, r.header)
	}
	var recs []SessionRecord
	for i := 0; i < 100; i++ { // the session row is written asynchronously
		recs, _ = e.m.store.Sessions(context.Background(), SessionFilter{CardID: e.cardID})
		if len(recs) == 1 && recs[0].Resumes == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("%+v", recs)
}

func TestInterruptedSessionTimesOutRetryable(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("66666666-6666-6666-6666-666666666666")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	c.mustPost("/scp81/admin", nil, nil)
	_ = c.c.Close()
	ev := e.ev.wait(t, EventSessionFinished)
	if ev.SessionOK || !ev.Retryable || !strings.Contains(ev.Detail, "did not resume") {
		t.Fatalf("finished %+v", ev)
	}
}

func TestScriptFailureEndsSession(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("77777777-7777-7777-7777-777777777777")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	next := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{SW: 0x6A88})
	if r := c.mustPost(next, h, b); r.status != 204 {
		t.Fatalf("%d", r.status)
	}
	ev := e.ev.wait(t, EventSessionFinished)
	if ev.SessionOK || ev.Retryable || !strings.Contains(ev.Detail, "6A88") {
		t.Fatalf("finished %+v", ev)
	}
}

func TestScriptStatusAndContentType(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("88888888-8888-8888-8888-888888888888")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	next := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	h, b := results(scp81.ContentTypeRFMResp, expanded.RAPDU{SW: 0x9000}) // RAM script answered as RFM
	if r := c.mustPost(next, h, b); r.status != 400 || !r.close {
		t.Fatalf("%d %v", r.status, r.header)
	}

	e2 := newEnv(t, twoStepPlan(t))
	e2.trigger("99999999-9999-9999-9999-999999999999")
	tk, _ = e2.handshake(e2.identity(0x40))
	c = e2.connect(tk)
	next = c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	if r := c.mustPost(next, map[string]string{"X-Admin-Script-Status": "security-error"}, nil); r.status != 204 {
		t.Fatalf("%d", r.status)
	}
	if ev := e2.ev.wait(t, EventSessionFinished); !strings.Contains(ev.Detail, "security-error") {
		t.Fatalf("%+v", ev)
	}
}

func TestProtocolHeaderRequired(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	tk, _ := e.handshake(e.identity(0x40))
	if r := e.connect(tk).mustPost("/scp81/admin", map[string]string{"X-Admin-Protocol": "globalplatform-remote-admin/2.0"}, nil); r.status != 400 {
		t.Fatalf("%d", r.status)
	}
}

// A URI outside the admin path is a 400 (and the connection closes), with or
// without a waiting session.
func TestUnknownURIRejected(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	for _, armed := range []bool{false, true} {
		if armed {
			e.trigger("00000000-0000-0000-0000-0000000000a1")
		}
		tk, _ := e.handshake(e.identity(0x40))
		r := e.connect(tk).mustPost("/unexpected", nil, nil)
		if r.status != 400 || !r.close {
			t.Fatalf("armed %v: %d close %v", armed, r.status, r.close)
		}
	}
}

func TestNoPendingSessionEnds(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	tk, _ := e.handshake(e.identity(0x40))
	r := e.connect(tk).mustPost("/scp81/admin", nil, nil)
	if r.status != 204 || r.header.Get("X-Admin-Next-URI") != "" {
		t.Fatalf("%d %v", r.status, r.header)
	}
}

func TestHandshakeFailureIsRetryable(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	tk, _ := e.handshake(e.identity(0x40))
	if r := e.keyReq("FAIL " + tk + " decrypt_error\n"); r != "OK" {
		t.Fatal(r)
	}
	ev := e.ev.wait(t, EventSessionFinished)
	if ev.SessionOK || !ev.Retryable || !strings.Contains(ev.Detail, "decrypt_error") {
		t.Fatalf("%+v", ev)
	}
	// The pending session is gone: a late connection gets the end of session.
	tk, _ = e.handshake(e.identity(0x40))
	if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 204 {
		t.Fatalf("%d", r.status)
	}
}

func TestRotatePSK(t *testing.T) {
	plan, _, err := BuildPlan("scp81_rotate_psk", map[string]any{"kvn": "41"}, nil)
	must(t, err)
	e := newEnv(t, plan)
	ctx := context.Background()
	must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending", labKeyset(labPSK41, labDEK40)))
	e.trigger("cccccccc-cccc-cccc-cccc-cccccccccccc")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	r := c.mustPost("/scp81/admin", nil, nil)
	sc, err := expanded.ParseScript(r.body)
	must(t, err)
	pk, err := globalplatform.ParsePutKey(sc.Commands[0].Value)
	must(t, err)
	if pk.NewKVN != 0x41 || pk.OldKVN != 0 || pk.P2 != 0x81 || len(pk.Keys) != 2 {
		t.Fatalf("PUT KEY %+v", pk)
	}
	clearPSK, err := globalplatform.DecryptKeyCBCZeroIV(labDEK40, pk.Keys[0].Ciphered)
	must(t, err)
	if !bytes.Equal(clearPSK[:pk.Keys[0].KeyLength], labPSK41) || !bytes.Equal(pk.Keys[0].KCV, mustHex("c55b06")) {
		t.Fatal("PSK not ciphered under the session DEK")
	}
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: []byte{0x41}, SW: 0x9000})
	if r := c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b); r.status != 204 {
		t.Fatalf("%d", r.status)
	}
	if ev := e.ev.wait(t, EventSessionFinished); !ev.SessionOK {
		t.Fatalf("%+v", ev)
	}
	keys, _ := e.m.store.Keys(ctx, e.cardID)
	st := map[int]string{}
	for _, k := range keys {
		st[k.KVN] = k.Status
	}
	if st[0x40] != "retired" || st[0x41] != "active" {
		t.Fatalf("key states %v", st)
	}
	if r := e.keyReq("PSK " + hex.EncodeToString(e.identity(0x40)) + "\n"); r != "NO" {
		t.Fatal("retired key still resolves")
	}
	if _, psk := e.handshake(e.identity(0x41)); !bytes.Equal(psk, labPSK41) {
		t.Fatal("new key does not resolve")
	}
	cc, _ := e.m.store.CardConfig(ctx, e.cardID)
	if cc.KVN != 0x41 {
		t.Fatal("card settings not on the new key set")
	}
}

func TestOpaqueIdentityExact(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	must(t, e.m.store.PutCardSettings(context.Background(), e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque",
		OpaqueIdentity: []byte("card-" + e.eid), KVN: 0x40, PSKKID: 1}))
	if r := e.keyReq("PSK " + hex.EncodeToString([]byte("CARD-"+e.eid)) + "\n"); r != "NO" {
		t.Fatal("opaque identity matched case-insensitively")
	}
	e.handshake([]byte("card-" + e.eid))
}

// syntheticIdentity is an operator-style opaque identity: n bytes from a
// fixed seed, the tail made unique per test card (synthetic, no real data).
func syntheticIdentity(e *env, n int) []byte {
	b := make([]byte, n)
	_, _ = mrand.NewChaCha8([32]byte{0x81, byte(n)}).Read(b)
	copy(b[n-13:], e.eid[19:])
	return b
}

// testDeriver stands in for an operator PSK derivation backend: an HMAC
// over the reference, the identity and the ICCID. Test only; it is not any
// real method.
type testDeriver struct{}

func (testDeriver) DerivePSK(_ context.Context, r keystore.DeriveRequest) ([]byte, error) {
	h := hmac.New(sha256.New, []byte(r.MasterKeyRef))
	h.Write(r.Identity)
	h.Write([]byte(r.Card.ICCID))
	return h.Sum(nil)[:16], nil
}

func init() {
	keystore.RegisterDeriver("test-hmac", func(keystore.Config, *zap.Logger) (keystore.PSKDeriver, error) { return testDeriver{}, nil })
}

func TestDerivedPSKWithLongOpaqueIdentity(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	ctx := context.Background()
	id := syntheticIdentity(e, 74)
	must(t, e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque", OpaqueIdentity: id,
		KVN: 0x40, PSKKID: 1, PSKSource: keystore.PSKDerived, PSKDeriver: "test-hmac", PSKMasterKeyRef: "lab-master-1"}))
	var iccid string
	must(t, e.db.Raw(`SELECT iccid FROM cards WHERE id = ?`, e.cardID).Scan(&iccid).Error)
	want, _ := testDeriver{}.DerivePSK(ctx, keystore.DeriveRequest{MasterKeyRef: "lab-master-1", Identity: id, Card: keystore.DeriveCard{ICCID: iccid}})
	e.trigger("dddddddd-dddd-dddd-dddd-dddddddddddd")
	tk, psk := e.handshake(id)
	if !bytes.Equal(psk, want) {
		t.Fatal("derived PSK not handed to the terminator")
	}
	c := e.connect(tk)
	if r := c.mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
	// Exact match only: one byte changed is unknown.
	other := append([]byte(nil), id...)
	other[40] ^= 0x01
	if r := e.keyReq("PSK " + hex.EncodeToString(other) + "\n"); r != "NO" {
		t.Fatal("near-identical identity accepted")
	}
	// A derived card needs a deriver and a reference.
	if err := e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque", OpaqueIdentity: id,
		KVN: 0x40, PSKKID: 1, PSKSource: keystore.PSKDerived}); err == nil {
		t.Fatal("derived PSK without a deriver accepted")
	}
}

func TestStoredPSKWith128ByteIdentity(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	ctx := context.Background()
	id := syntheticIdentity(e, 128)
	must(t, e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque", OpaqueIdentity: id, KVN: 0x40, PSKKID: 1}))
	if _, psk := e.handshake(id); !bytes.Equal(psk, labPSK40) {
		t.Fatal("stored PSK not resolved")
	}
	if err := e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque",
		OpaqueIdentity: make([]byte, 256), KVN: 0x40, PSKKID: 1}); err == nil {
		t.Fatal("256-byte identity accepted")
	}
}

func TestPlanValidation(t *testing.T) {
	for _, p := range []Plan{
		{},
		{Steps: []Step{{Kind: "ram", ScriptHex: "zz"}}},
		{Steps: []Step{{Kind: "ram", ScriptHex: "aa0100"}}},
		{Steps: []Step{{Kind: "rfm", ScriptHex: "ae80220500b00000000000", Target: "//aid/A0/00"}}},
		{Steps: []Step{{Kind: "put_key"}}},
		{Steps: []Step{{Kind: "other", ScriptHex: "ae80220500b00000000000"}}},
	} {
		if err := p.Validate(); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	if _, _, err := BuildPlan("scp81_rfm_read_file", map[string]any{"fid": "6F07"}, nil); err == nil {
		t.Error("RFM template without an AID accepted")
	}
}

func mustAddr(s string) netip.Addr { return netip.MustParseAddr(s) }

// labKeyset is an SCP81 key set: PSK (KID 1) and DEK (KID 2), copies.
func labKeyset(psk, dek []byte) []keystore.KeyValue {
	return []keystore.KeyValue{
		{KID: 1, Type: keystore.TypePSK, Value: append([]byte(nil), psk...)},
		{KID: 2, Type: keystore.TypeDEK, Value: append([]byte(nil), dek...)},
	}
}

func testWrapper(t *testing.T) *keystore.SoftwareWrapper {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	w, err := keystore.NewSoftwareWrapper(k)
	must(t, err)
	return w
}

// testLogger logs to the test with SCP81_TEST_LOG=1, else nowhere.
func testLogger(t *testing.T) *zap.Logger {
	if os.Getenv("SCP81_TEST_LOG") == "" {
		return zap.NewNop()
	}
	return zaptest.NewLogger(t)
}
