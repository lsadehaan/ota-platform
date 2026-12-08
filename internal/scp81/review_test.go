package scp81

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/expanded"
	"ota-platform/pkg/globalplatform"
	"ota-platform/pkg/scp81"
)

// Regression tests for the Codex review (docs/reviews/scp81-server-codex.md).

// noFinish asserts that no session_finished event arrives for a while.
func (e *env) noFinish(t *testing.T, d time.Duration) {
	t.Helper()
	time.Sleep(d)
	e.ev.mu.Lock()
	defer e.ev.mu.Unlock()
	for _, ev := range e.ev.events {
		if ev.Type == EventSessionFinished {
			t.Fatalf("unexpected session end: %+v", ev)
		}
	}
}

// Finding 1: a failed handshake proves nothing about who sent the identity,
// so it must not end the card's pending session.
func TestHandshakeFailureLeavesSessionWaiting(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb")
	for i := 0; i < 3; i++ {
		tk, _ := e.handshake(e.identity(0x40))
		if r := e.keyReq("FAIL " + tk + " decrypt_error\n"); r != "OK" {
			t.Fatal(r)
		}
	}
	e.noFinish(t, 200*time.Millisecond)
	// The real card still gets its session.
	tk, _ := e.handshake(e.identity(0x40))
	if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
}

// Finding 2: only the last exchange can be repeated, and only with the same
// request; older URIs are refused without disturbing the session.
func TestResumeOnlyRepeatsTheLastExchange(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("12121212-1212-1212-1212-121212121212")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	n1 := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: mustHex("E012C00401400188"), SW: 0x9000})
	second := c.mustPost(n1, h, b)
	n2 := second.header.Get("X-Admin-Next-URI")
	_ = c.c.Close()

	resume := func(uri string, hdr map[string]string, body []byte) *reply {
		tk, _ := e.handshake(e.identity(0x40))
		x := map[string]string{"X-Admin-Resume": "true"}
		for k, v := range hdr {
			x[k] = v
		}
		return e.connect(tk).mustPost(uri, x, body)
	}
	// The first exchange is obsolete: replaying it would resend script 1.
	if r := resume("/scp81/admin", nil, nil); r.status != 400 {
		t.Fatalf("obsolete URI: %d", r.status)
	}
	// The last URI with other results is not a repeat.
	h2, b2 := results(scp81.ContentTypeRAMResp, expanded.RAPDU{SW: 0x6A88})
	if r := resume(n1, h2, b2); r.status != 400 {
		t.Fatalf("different body: %d", r.status)
	}
	e.noFinish(t, 100*time.Millisecond)
	// The same request again: the same response.
	tk, _ = e.handshake(e.identity(0x40))
	c = e.connect(tk)
	h["X-Admin-Resume"] = "true"
	r := c.mustPost(n1, h, b)
	if r.status != 200 || r.header.Get("X-Admin-Next-URI") != n2 || string(r.body) != string(second.body) {
		t.Fatalf("replay %d %v", r.status, r.header)
	}
	h, b = results(scp81.ContentTypeRFMResp, expanded.RAPDU{SW: 0x9000}, expanded.RAPDU{Data: mustHex("080910101032547698"), SW: 0x9000})
	if r := c.mustPost(n2, h, b); r.status != 204 {
		t.Fatalf("end %d", r.status)
	}
	if ev := e.ev.wait(t, EventSessionFinished); !ev.SessionOK {
		t.Fatalf("%+v", ev)
	}
}

// Finding 3: after a takeover, the old connection gets 409 and cannot
// advance or fail the session.
func TestTakeoverFencesTheOldConnection(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("13131313-1313-1313-1313-131313131313")
	tk, _ := e.handshake(e.identity(0x40))
	old := e.connect(tk)
	n1 := old.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	tk, _ = e.handshake(e.identity(0x40))
	c := e.connect(tk)
	if r := c.mustPost("/scp81/admin", map[string]string{"X-Admin-Resume": "true"}, nil); r.status != 200 {
		t.Fatalf("takeover %d", r.status)
	}
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{SW: 0x9000})
	if r := old.mustPost(n1, h, b); r.status != 409 || !r.close {
		t.Fatalf("old connection %d", r.status)
	}
	if r := c.mustPost(n1, h, b); r.status != 200 || r.header.Get("Content-Type") != scp81.ContentTypeRFM {
		t.Fatalf("new connection %d %v", r.status, r.header)
	}
	e.noFinish(t, 50*time.Millisecond)
}

// Finding 6: the resume timer of an interruption the card already resumed
// from does nothing, even if its callback runs after the takeover.
func TestStaleResumeTimerIgnored(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("14141414-1414-1414-1414-141414141414")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	c.mustPost("/scp81/admin", nil, nil)
	_ = c.c.Close()
	var s *session
	var gen uint64
	for i := 0; i < 100 && gen == 0; i++ {
		time.Sleep(10 * time.Millisecond)
		e.m.mu.Lock()
		s = e.m.sessions[e.cardID]
		e.m.mu.Unlock()
		s.mu.Lock()
		if s.connID == 0 {
			gen = s.interruption
		}
		s.mu.Unlock()
	}
	if gen == 0 {
		t.Fatal("session not interrupted")
	}
	tk, _ = e.handshake(e.identity(0x40))
	if r := e.connect(tk).mustPost("/scp81/admin", map[string]string{"X-Admin-Resume": "true"}, nil); r.status != 200 {
		t.Fatalf("resume %d", r.status)
	}
	s.resumeExpired(gen) // the late callback of the stopped timer
	e.noFinish(t, 100*time.Millisecond)
}

// Finding 8: a fatal TLS error on an established connection ends the
// session instead of waiting for a resume.
func TestConnTLSFailureEndsSession(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("15151515-1515-1515-1515-151515151515")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	c.mustPost("/scp81/admin", nil, nil)
	if r := e.keyReq("END " + strings.Repeat("cd", 16) + " bad_record_mac\n"); r != "OK" {
		t.Fatal(r) // unknown ticket: answered, ignored
	}
	if r := e.keyReq("END " + tk + " bad_record_mac\n"); r != "OK" {
		t.Fatal(r)
	}
	ev := e.ev.wait(t, EventSessionFinished)
	if ev.SessionOK || !ev.Retryable || !strings.Contains(ev.Detail, "TLS connection failed (bad_record_mac)") {
		t.Fatalf("%+v", ev)
	}
}

func rotatePlan(t *testing.T) *Plan {
	plan, _, err := BuildPlan("scp81_rotate_psk", map[string]any{"kvn": "41"}, nil)
	must(t, err)
	return plan
}

func keyStates(t *testing.T, e *env) map[int]string {
	keys, err := e.m.store.Keys(context.Background(), e.cardID)
	must(t, err)
	st := map[int]string{}
	for _, k := range keys {
		st[k.KVN] = k.Status
	}
	return st
}

// Findings 4 and 5: activation needs the card's confirmation of the key
// set sent, and the very set that was sent.
func TestPutKeyActivationChecks(t *testing.T) {
	ctx := context.Background()
	kcvs := append(globalplatform.KCVPSK(labPSK41), mustKCV(t, labDEK40)...)
	cases := []struct {
		name    string
		data    []byte
		replace bool
		ok      bool
		want    string
	}{
		{"kvn and kcvs", append([]byte{0x41}, kcvs...), false, true, ""},
		{"wrong kvn", []byte{0x42}, false, false, "does not confirm key set 41"},
		{"wrong kcvs", append([]byte{0x41}, 0, 0, 0, 0, 0, 0), false, false, "does not confirm"},
		{"kvn only", []byte{0x41}, false, false, "does not confirm"},
		{"set replaced", append([]byte{0x41}, kcvs...), true, false, "changed after PUT KEY was sent"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, rotatePlan(t))
			must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending", labKeyset(labPSK41, labDEK40)))
			e.trigger(fmt.Sprintf("16161616-1616-1616-1616-%012d", i))
			tk, _ := e.handshake(e.identity(0x40))
			c := e.connect(tk)
			r := c.mustPost("/scp81/admin", nil, nil)
			if r.status != 200 {
				t.Fatalf("%d", r.status)
			}
			if tc.replace { // an import replaces the pending set meanwhile
				must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending", labKeyset(labPSK41, labDEK40)))
			}
			h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: tc.data, SW: 0x9000})
			c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b)
			ev := e.ev.wait(t, EventSessionFinished)
			if ev.SessionOK != tc.ok || !strings.Contains(ev.Detail, tc.want) {
				t.Fatalf("%+v", ev)
			}
			st := keyStates(t, e)
			if tc.ok && (st[0x41] != "active" || st[0x40] != "retired") || !tc.ok && (st[0x41] != "pending" || st[0x40] != "active") {
				t.Fatalf("key states %v", st)
			}
		})
	}
}

func mustKCV(t *testing.T, k []byte) []byte {
	kcv, err := globalplatform.KCVAES(k)
	must(t, err)
	return kcv
}

// Finding 5: PUT KEY is not sent for a set without the PSK and DEK the
// card's settings use, nor for a card whose PSK is derived.
func TestPutKeyRefusedForUnusableSets(t *testing.T) {
	ctx := context.Background()
	t.Run("dek only", func(t *testing.T) {
		e := newEnv(t, rotatePlan(t))
		must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending",
			[]keystore.KeyValue{{KID: 2, Type: keystore.TypeDEK, Value: append([]byte(nil), labDEK40...)}}))
		e.trigger("17171717-1717-1717-1717-171717171717")
		tk, _ := e.handshake(e.identity(0x40))
		if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 204 {
			t.Fatalf("%d", r.status)
		}
		if ev := e.ev.wait(t, EventSessionFinished); ev.SessionOK || !strings.Contains(ev.Detail, "must hold the PSK at key identifier 01") {
			t.Fatalf("%+v", ev)
		}
		if st := keyStates(t, e); st[0x40] != "active" {
			t.Fatalf("%v", st)
		}
	})
	t.Run("derived psk", func(t *testing.T) {
		e := newEnv(t, rotatePlan(t))
		must(t, e.m.store.PutCardSettings(ctx, e.cardID, CardSettings{SDAID: labISD, EID: e.eid, IdentityFormat: "sgp02", KVN: 0x40, PSKKID: 1,
			PSKSource: keystore.PSKDerived, PSKDeriver: "test-hmac", PSKMasterKeyRef: "lab-master-1"}))
		must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending", labKeyset(labPSK41, labDEK40)))
		e.trigger("18181818-1818-1818-1818-181818181818")
		tk, _ := e.handshake(e.identity(0x40))
		if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 204 {
			t.Fatalf("%d", r.status)
		}
		if ev := e.ev.wait(t, EventSessionFinished); ev.SessionOK || !strings.Contains(ev.Detail, "PSK is derived") {
			t.Fatalf("%+v", ev)
		}
	})
}

// Finding 7: an SGP.02 card gets the indefinite length coding, also for a
// custom script written in the definite one.
func TestSGP02ScriptsGoIndefinite(t *testing.T) {
	plan := &Plan{Steps: []Step{{Name: "get data", Kind: KindRAM, ScriptHex: "AA07220580CA00E000"}}}
	must(t, plan.Validate())
	e := newEnv(t, plan)
	e.trigger("19191919-1919-1919-1919-191919191919")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	r := c.mustPost("/scp81/admin", nil, nil)
	if r.status != 200 || string(r.body) != string(mustHex("AE80220580CA00E0000000")) {
		t.Fatalf("%d %X", r.status, r.body)
	}
	// The results are attributed against the script as sent.
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: mustHex("E012"), SW: 0x9000})
	if r := c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b); r.status != 204 {
		t.Fatalf("%d", r.status)
	}
	if ev := e.ev.wait(t, EventSessionFinished); !ev.SessionOK {
		t.Fatalf("%+v", ev)
	}
}

// Finding 12: Content-Type parameters compare as values, quoted or not.
func TestSameMediaType(t *testing.T) {
	want := scp81.ContentTypeRAMResp
	for _, got := range []string{want, strings.ToUpper(want), strings.ReplaceAll(want, "version=1.0", `version="1.0"`),
		strings.ReplaceAll(want, ";", " ; ")} {
		if !sameMediaType(got, want) {
			t.Errorf("%q should match %q", got, want)
		}
	}
	for _, got := range []string{scp81.ContentTypeRFMResp, strings.ReplaceAll(want, "version=1.0", "version=2.0"), want + ";x=1", ""} {
		if sameMediaType(got, want) {
			t.Errorf("%q should not match %q", got, want)
		}
	}
}

// Finding 9: an opaque identity cannot take the SGP.02 shape (it would be
// matched case-insensitively).
func TestOpaqueIdentityWithSGP02ShapeRejected(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	err := e.m.store.PutCardSettings(context.Background(), e.cardID, CardSettings{SDAID: labISD, IdentityFormat: "opaque",
		OpaqueIdentity: e.identity(0x40), KVN: 0x40, PSKKID: 1})
	if err == nil || !strings.Contains(err.Error(), "SGP.02 identity format") {
		t.Fatalf("%v", err)
	}
}

// Finding 11: an over-long key service line is refused at once.
func TestKeyServiceLineBounded(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	start := time.Now()
	if r := e.keyReq("PSK " + strings.Repeat("41", 4096)); r != "" {
		t.Fatalf("%q", r)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("over-long line not refused at once")
	}
}

// Finding 10: a terminator under another uid needs a shared socket group.
func TestSidecarUIDNeedsSocketGroup(t *testing.T) {
	t.Setenv("SCP81_SOCKET_DIR", t.TempDir())
	t.Setenv("SCP81_SIDECAR_UID", strconv.Itoa(os.Getuid()+1))
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "SCP81_SOCKET_GID") {
		t.Fatalf("%v", err)
	}
	t.Setenv("SCP81_SOCKET_GID", strconv.Itoa(os.Getgid()))
	c, err := ConfigFromEnv()
	must(t, err)
	ln, err := listenUnix(c.SocketDir, "key.sock", c.SocketGID)
	must(t, err)
	defer func() { _ = ln.Close() }()
	for _, p := range []string{c.SocketDir, c.SocketDir + "/key.sock"} {
		fi, err := os.Stat(p)
		must(t, err)
		if fi.Mode().Perm()&0o070 == 0 || fi.Mode().Perm()&0o007 != 0 {
			t.Fatalf("%s mode %v", p, fi.Mode())
		}
	}
}

// Re-review (docs/reviews/scp81-server-codex-rereview.md) regressions.

// B3: a resume with a bad X-Admin-Protocol is refused before it takes the
// session over; the session is untouched.
func TestBadResumeDoesNotTakeOver(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("20202020-2020-2020-2020-202020202020")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	n1 := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	tk2, _ := e.handshake(e.identity(0x40))
	r := e.connect(tk2).mustPost("/scp81/admin", map[string]string{"X-Admin-Resume": "true", "X-Admin-Protocol": "globalplatform-remote-admin/2.0"}, nil)
	if r.status != 400 {
		t.Fatalf("bad resume %d", r.status)
	}
	// The original connection still owns the session.
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{SW: 0x9000})
	if r := c.mustPost(n1, h, b); r.status != 200 {
		t.Fatalf("owner %d", r.status)
	}
	e.noFinish(t, 50*time.Millisecond)
}

// B4: an END that arrives before the admin connection is bound, or after it
// closed, still ends the session as a TLS failure.
func TestEndBeforeBindAndAfterClose(t *testing.T) {
	t.Run("before bind", func(t *testing.T) {
		e := newEnv(t, twoStepPlan(t))
		e.trigger("21212121-2121-2121-2121-212121212121")
		tk, _ := e.handshake(e.identity(0x40))
		if r := e.keyReq("END " + tk + " bad_record_mac\n"); r != "OK" {
			t.Fatal(r)
		}
		// The plaintext the terminator had relayed before the failure is
		// not trusted: no session starts on it.
		if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 400 {
			t.Fatalf("%d", r.status)
		}
		e.noFinish(t, 50*time.Millisecond)
		e.m.mu.Lock()
		_, waiting := e.m.pending[e.cardID]
		e.m.mu.Unlock()
		if !waiting {
			t.Fatal("pending session consumed by a failed connection")
		}
	})
	t.Run("after close", func(t *testing.T) {
		e := newEnv(t, twoStepPlan(t))
		e.trigger("22222222-2121-2121-2121-212121212121")
		tk, _ := e.handshake(e.identity(0x40))
		c := e.connect(tk)
		c.mustPost("/scp81/admin", nil, nil)
		_ = c.c.Close() // seen as a transport loss first
		time.Sleep(100 * time.Millisecond)
		if r := e.keyReq("END " + tk + " decode_error\n"); r != "OK" {
			t.Fatal(r)
		}
		ev := e.ev.wait(t, EventSessionFinished)
		if ev.SessionOK || !ev.Retryable || !strings.Contains(ev.Detail, "TLS connection failed (decode_error)") {
			t.Fatalf("%+v", ev)
		}
	})
}

// Policy C: after a session ended, a resume gets 204 (restart, nothing to
// do: Amendment B 3.5); a continuation without X-Admin-Resume is an error
// (Amendment B 3.4.2).
func TestRequestsAfterTheSessionEnded(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("23232323-2323-2323-2323-232323232323")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	n1 := c.mustPost("/scp81/admin", nil, nil).header.Get("X-Admin-Next-URI")
	h1, b1 := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: mustHex("E012"), SW: 0x9000})
	n2 := c.mustPost(n1, h1, b1).header.Get("X-Admin-Next-URI")
	h2, b2 := results(scp81.ContentTypeRFMResp, expanded.RAPDU{SW: 0x9000}, expanded.RAPDU{Data: mustHex("080910101032547698"), SW: 0x9000})
	if r := c.mustPost(n2, h2, b2); r.status != 204 {
		t.Fatalf("end %d", r.status)
	}
	e.ev.wait(t, EventSessionFinished)
	post := func(uri string, h map[string]string, b []byte) int {
		tk, _ := e.handshake(e.identity(0x40))
		return e.connect(tk).mustPost(uri, h, b).status
	}
	h2["X-Admin-Resume"] = "true"
	if st := post(n2, h2, b2); st != 204 {
		t.Fatalf("final exchange repeated: %d", st)
	}
	if st := post(n1, h1, b1); st != 400 {
		t.Fatalf("stale continuation without resume: %d", st)
	}
	h1["X-Admin-Resume"] = "true"
	if st := post(n1, h1, b1); st != 204 {
		t.Fatalf("stale resume: %d", st)
	}
	if st := post("/scp81/admin", nil, nil); st != 204 {
		t.Fatalf("new first POST, nothing pending: %d", st)
	}
}

// B8: only the exact URIs handed out: no query, no escaped aliases.
func TestRequestTargetMustBeExact(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("24242424-2424-2424-2424-242424242424")
	for _, uri := range []string{"/scp81/admin?x=1", "/scp81/%61dmin", "/scp81/admin?"} {
		tk, _ := e.handshake(e.identity(0x40))
		if r := e.connect(tk).mustPost(uri, nil, nil); r.status != 400 {
			t.Fatalf("%s: %d", uri, r.status)
		}
	}
	tk, _ := e.handshake(e.identity(0x40))
	if r := e.connect(tk).mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
}

// B6: session rows are written in state order; a late snapshot does not
// overwrite the final state.
func TestPersistKeepsTheFinalState(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	e.trigger("25252525-2525-2525-2525-252525252525")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	c.mustPost("/scp81/admin", nil, nil)
	e.m.mu.Lock()
	s := e.m.sessions[e.cardID]
	e.m.mu.Unlock()
	s.mu.Lock()
	s.persistSeq++ // an "in progress" snapshot taken now ...
	early := s.persistSeq
	s.mu.Unlock()
	s.finish("failed", "test end", false)
	s.writeMu.Lock()
	stale := early < s.written // ... arrives after the final one: skipped
	s.writeMu.Unlock()
	if !stale {
		t.Fatal("final snapshot not newer")
	}
	recs, err := e.m.store.Sessions(context.Background(), SessionFilter{CardID: e.cardID})
	must(t, err)
	if len(recs) != 1 || recs[0].Status != "failed" {
		t.Fatalf("%+v", recs)
	}
}

// B2: a PUT KEY answer with the right data but a warning status word does
// not activate the new key set.
func TestPutKeyWarningStatusRefused(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, rotatePlan(t))
	must(t, e.m.store.PutKeyset(ctx, e.cardID, 0x41, "pending", labKeyset(labPSK41, labDEK40)))
	e.trigger("26262626-2626-2626-2626-262626262626")
	tk, _ := e.handshake(e.identity(0x40))
	c := e.connect(tk)
	r := c.mustPost("/scp81/admin", nil, nil)
	kcvs := append(globalplatform.KCVPSK(labPSK41), mustKCV(t, labDEK40)...)
	h, b := results(scp81.ContentTypeRAMResp, expanded.RAPDU{Data: append([]byte{0x41}, kcvs...), SW: 0x6281})
	c.mustPost(r.header.Get("X-Admin-Next-URI"), h, b)
	if ev := e.ev.wait(t, EventSessionFinished); ev.SessionOK {
		t.Fatalf("%+v", ev)
	}
	if st := keyStates(t, e); st[0x41] != "pending" || st[0x40] != "active" {
		t.Fatalf("key states %v", st)
	}
}
