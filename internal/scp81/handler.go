package scp81

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/expanded"
	"ota-platform/pkg/globalplatform"
	"ota-platform/pkg/scp81"
)

// maxBody bounds a card's POST body (a response script).
const maxBody = 64 << 10

// backendTimeout bounds the key store, HSM and database work of one request.
const backendTimeout = 15 * time.Second

// ServeHTTP handles the card's POSTs (Amendment B 3.4, 3.5; SGP.02 2.4.4).
//
//   - First POST to AdminPath, no body: the first script (200) or, with
//     nothing to do, 204 without X-Admin-Next-URI (end of session).
//   - POST to the last X-Admin-Next-URI with the results: the next script,
//     or 204 to end; a failed script also ends the session.
//   - X-Admin-Resume: true on the first POST of a new connection continues
//     an interrupted session: either the card repeats its last request (same
//     URI, body and script status), which gets the same response again, or
//     it posts the results to the last Next-URI. Older URIs are refused.
//   - Wrong X-Admin-Protocol, Content-Type or URI: 400 and the connection
//     closes; the session fails.
//   - A request on a connection that no longer carries the session (another
//     connection took it over with a resume, or the card already has one
//     open): 409, closed; the session is not touched.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ci := connInfoFrom(r.Context())
	if ci == nil {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	req := &adminRequest{
		path:         r.URL.Path,
		resume:       strings.EqualFold(strings.TrimSpace(r.Header.Get(scp81.HeaderResume)), "true"),
		protocolOK:   r.Header.Get(scp81.HeaderProtocol) == scp81.ProtocolValue,
		from:         r.Header.Get(scp81.HeaderFrom),
		scriptStatus: r.Header.Get(scp81.HeaderScriptStatus),
		mediaType:    mediaType(r.Header.Get("Content-Type")),
		bodySum:      sha256.Sum256(body),
	}
	path := req.path
	log := m.logger.With(zap.String("card_id", ci.Ref.CardID), zap.Uint64("conn", ci.ID), zap.String("uri", path))

	// Only the exact URIs this server hands out (no query, no escaping that
	// would alias them): anything else is a client error, whether or not a
	// session waits (Amendment B 3.4.2; G8 ras_rejects_unexpected_uri).
	if (path != m.cfg.AdminPath && !strings.HasPrefix(path, m.cfg.AdminPath+"/")) ||
		r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.EscapedPath() != path {
		log.Info("scp81: request to a URI this server did not hand out")
		writeEnd(w, http.StatusBadRequest)
		return
	}
	if reason := ci.tlsFailure(); reason != "" {
		// The terminator reported a fatal TLS error on this connection;
		// whatever plaintext was still buffered is not trusted.
		writeEnd(w, http.StatusBadRequest)
		return
	}
	s, code, why := m.sessionFor(r.Context(), ci, req)
	if s == nil {
		log.Info("scp81: no session for request", zap.Int("status", code), zap.String("reason", why))
		if code == 0 {
			panic(http.ErrAbortHandler) // closes the connection: the card tries again, as after any lost one
		}
		writeEnd(w, code)
		return
	}
	// Bound the key store, HSM and database work done for this request
	// under the session lock.
	ctx, cancel := context.WithTimeout(r.Context(), backendTimeout)
	defer cancel()

	// Everything below runs under s.mu, so a takeover by another connection
	// cannot interleave with this request's checks and state changes.
	s.mu.Lock()
	if s.connID != ci.ID {
		s.mu.Unlock()
		log.Info("scp81: request on a connection that no longer carries the session", zap.String("session_id", s.id))
		writeEnd(w, http.StatusConflict)
		return
	}
	if s.done {
		s.mu.Unlock()
		writeEnd(w, http.StatusNoContent)
		return
	}
	if !req.protocolOK {
		s.protocolError(w, "X-Admin-Protocol is not "+scp81.ProtocolValue)
		return
	}
	s.postsOnConn++
	if req.resume && s.postsOnConn > 1 {
		s.protocolError(w, "X-Admin-Resume on a request that is not the first of its connection")
		return
	}
	if s.last != nil && path == s.last.path {
		switch {
		case !req.resume || s.postsOnConn != 1:
			s.protocolError(w, "repeated request without X-Admin-Resume")
		case !s.last.sameRequest(req):
			s.protocolError(w, "the resumed request differs from the original")
		default:
			c := s.last.resp
			s.mu.Unlock()
			log.Info("scp81: resumed request replayed", zap.String("session_id", s.id))
			writeCached(w, c)
		}
		return
	}
	switch {
	case s.sent < 0:
		if path != m.cfg.AdminPath || len(body) != 0 {
			s.protocolError(w, "the first request must be an empty POST to "+m.cfg.AdminPath)
			return
		}
	case path == s.expectURI:
		ok, perr := s.takeResults(ctx, r.Header, body)
		if perr != nil {
			s.protocolError(w, perr.Error())
			return
		}
		if !ok {
			c := s.cacheEnd(req)
			errText := s.lastError()
			done := s.markDone("failed", errText)
			s.mu.Unlock()
			writeCached(w, c)
			if done {
				s.afterFinish("failed", errText, false)
			}
			return
		}
	default:
		s.protocolError(w, "request to an unknown or obsolete URI")
		return
	}
	c, finished, failure := s.nextResponse(ctx, req)
	status := ""
	switch {
	case failure != "":
		status = "failed"
	case finished:
		status = "completed"
	}
	done := status != "" && s.markDone(status, failure)
	s.mu.Unlock()
	writeCached(w, c)
	if done {
		s.afterFinish(status, failure, false)
	}
}

// adminRequest is what the session logic needs of a card's POST.
type adminRequest struct {
	path, from   string
	resume       bool
	protocolOK   bool // X-Admin-Protocol is globalplatform-remote-admin/1.0
	scriptStatus string
	mediaType    string
	bodySum      [sha256.Size]byte
}

// exchange is the last request answered and its response: the only one a
// resume may repeat (Amendment B 3.5).
type exchange struct {
	path         string
	scriptStatus string
	mediaType    string
	bodySum      [sha256.Size]byte
	resp         *cachedResponse
}

func (x *exchange) sameRequest(r *adminRequest) bool {
	return x.scriptStatus == r.scriptStatus && x.mediaType == r.mediaType && x.bodySum == r.bodySum
}

// resumeTarget reports whether a resume request may continue the session:
// it repeats the last request exactly, or posts to the last Next-URI.
// Called with s.mu held.
func (s *session) resumeTarget(r *adminRequest) bool {
	if s.last != nil && r.path == s.last.path {
		return s.last.sameRequest(r)
	}
	return s.expectURI != "" && r.path == s.expectURI
}

// sessionFor finds or starts the session of the request's card. Lock
// order: s.mu, then m.mu (m.mu is never held while waiting for a session).
func (m *Manager) sessionFor(ctx context.Context, ci *ConnInfo, r *adminRequest) (*session, int, string) {
	card := ci.Ref.CardID
	for {
		m.mu.Lock()
		s := m.sessions[card]
		if s == nil {
			return m.firstRequest(ctx, ci, r) // releases m.mu
		}
		m.mu.Unlock()
		s.mu.Lock()
		m.mu.Lock()
		if m.sessions[card] != s { // ended or replaced meanwhile
			m.mu.Unlock()
			s.mu.Unlock()
			continue
		}
		ns, code, why := m.attach(ci, s, r)
		if ns != nil && ns != s {
			m.mu.Unlock()
			s.mu.Unlock()
			return m.startSession(ctx, ns, false)
		}
		m.mu.Unlock()
		s.mu.Unlock()
		if ns == s && code == 0 && why == "resumed" {
			go s.persist()
			m.logger.Info("scp81: session resumed", zap.String("session_id", s.id), zap.String("card_id", card))
		}
		return ns, code, why
	}
}

// attach decides what a request does to the card's live session. Called
// with s.mu and m.mu held. It returns s (the request continues it), a new
// session (restart), or nil with a status for the request.
func (m *Manager) attach(ci *ConnInfo, s *session, r *adminRequest) (*session, int, string) {
	switch {
	case s.connID == ci.ID:
		return s, 0, ""
	case r.resume:
		// A resume on a new TLS connection (authenticated with the card's
		// key) takes the session over, also before the old connection's
		// close was seen: the card only resumes after losing it. Requests
		// still arriving on the old connection then get 409. The resume is
		// checked in full first: a bad one is refused and the session is
		// left as it was.
		if s.done || !r.protocolOK || !s.resumeTarget(r) {
			return nil, http.StatusBadRequest, "resume with a bad header, to an unknown or obsolete URI, or with a different request"
		}
		if s.connID != 0 {
			m.logger.Info("scp81: resume takes over a connection not yet seen closed", zap.String("session_id", s.id))
		}
		s.connID, s.info, s.postsOnConn, s.state = ci.ID, ci, 0, "connected"
		s.interruption++ // a resume timer already running is now stale
		s.resumes++
		if s.resumeTimer != nil {
			s.resumeTimer.Stop()
		}
		return s, 0, "resumed"
	case s.connID != 0:
		return nil, http.StatusConflict, "the card already has an admin session open"
	case r.path == m.cfg.AdminPath && r.protocolOK:
		// A fresh first POST after an interruption: the card did not
		// resume. Policy: restart the plan from its first script. This is
		// a recovery extension (Amendment B 3.5 lets the server restart
		// after a resume request; a retry trigger restarts the plan as
		// well): scripts already run are sent again, see docs/scp81.md.
		s.abandonLocked("restarted by the card")
		delete(m.sessions, s.p.cardID)
		ns := m.newSession(s.p, ci, r.from)
		m.sessions[s.p.cardID] = ns
		return ns, 0, ""
	default:
		return nil, http.StatusBadRequest, "request without X-Admin-Resume on an interrupted session"
	}
}

// firstRequest handles a request for a card without a live session. The
// first POST of a pending session starts it; a first POST with nothing
// pending gets 204 (no work). A resume of a session this server no longer
// holds (ended, expired, lost) gets 204 too: Amendment B 3.5 lets the RAS
// restart a resumed session from its beginning, and with no state left that
// restart has nothing to run, which ends administration cleanly. Anything
// else (a continuation without X-Admin-Resume, a bad X-Admin-Protocol) is
// an unexpected request: 400 (Amendment B 3.4.2). Called with m.mu held;
// releases it.
func (m *Manager) firstRequest(ctx context.Context, ci *ConnInfo, r *adminRequest) (*session, int, string) {
	card := ci.Ref.CardID
	isFirst := r.path == m.cfg.AdminPath && !r.resume && r.protocolOK
	m.mu.Unlock()
	if isFirst {
		ns, err := m.begin(ctx, ci, r)
		if err != nil {
			m.logger.Warn("scp81: cannot start the card's session now, its connection is closed", zap.String("card_id", card), zap.Error(err))
			return nil, 0, "not possible now"
		}
		if ns != nil {
			return m.startSession(ctx, ns, true)
		}
	}
	switch {
	case isFirst:
		return nil, http.StatusNoContent, "no admin session is waiting for this card"
	case r.resume && r.protocolOK:
		return nil, http.StatusNoContent, "resume of a session this server does not hold: restarted, nothing to do"
	default:
		return nil, http.StatusBadRequest, "no session for this request (ended, expired or never started)"
	}
}

// begin creates the session for the trigger that the card was sent, nil if there
// is none. The card stays with this engine meanwhile; afterwards its session
// keeps it here (Busy).
func (m *Manager) begin(ctx context.Context, ci *ConnInfo, r *adminRequest) (*session, error) {
	card := ci.Ref.CardID
	leave, ok := m.enter(card)
	if !ok {
		return nil, errors.New("another engine takes the card over")
	}
	defer leave()
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.waiting.byCard[card]
	if p == nil {
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(ctx, backendTimeout)
		found, err := m.recall(ctx, card)
		cancel()
		m.mu.Lock()
		if err != nil {
			return nil, err
		}
		// The executor can have ended the wait meanwhile, or sent another trigger.
		if p = m.waiting.byCard[card]; p == nil && !m.released.has(card) {
			p = found
		}
	}
	if p == nil {
		return nil, nil
	}
	if m.sessions[card] != nil {
		return nil, errors.New("the card has another connection that was faster")
	}
	m.released.add(card) // used up: another connection may be looking it up now
	m.waiting.connected(p, time.Now())
	ns := m.newSession(p, ci, r.from)
	m.sessions[card] = ns
	return ns, nil
}

// startSession records the session before its first script goes out. If that
// fails the card gets nothing, and another trigger if it has attempts left.
func (m *Manager) startSession(ctx context.Context, s *session, announce bool) (*session, int, string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := m.store.insertSession(ctx, s, m.fence); err != nil {
		m.logger.Error("scp81: cannot record the card's session, its connection is closed", zap.String("card_id", s.p.cardID), zap.Error(err))
		s.finish("failed", "the session could not be recorded in the database", true)
		return nil, 0, "not possible now"
	}
	if announce {
		m.publish(s.p, s.id, EventSessionStarted, false, false, "", nil)
	}
	m.logger.Info("scp81: session started", zap.String("session_id", s.id), zap.String("card_id", s.p.cardID),
		zap.String("campaign_id", s.p.campaignID), zap.String("key", s.info.Ref.String()),
		zap.String("cipher", s.info.Cipher), zap.Int("mfl", s.info.MFL), zap.String("agent_id", s.agentID))
	return s, 0, ""
}

// nextResponse prepares the response to path: the next script or the end.
// Called with s.mu held. failure is set when the server could not build a
// script (the session ends).
func (s *session) nextResponse(ctx context.Context, r *adminRequest) (c *cachedResponse, finished bool, failure string) {
	if s.next >= len(s.p.plan.Steps) {
		return s.cacheEnd(r), true, ""
	}
	step := s.p.plan.Steps[s.next]
	script, err := s.m.materialize(ctx, s, &step)
	if err != nil {
		s.results = append(s.results, StepResult{Name: step.Name, Kind: step.Kind, Target: step.Target, Status: "failed", Error: err.Error()})
		return s.cacheEnd(r), false, "script " + fmt.Sprint(s.next+1) + ": " + err.Error()
	}
	uri := s.nextURI()
	h := http.Header{}
	// Exact spellings (header map keys are written as stored).
	h["X-Admin-Protocol"] = []string{scp81.ProtocolValue}
	h["Content-Type"] = []string{step.ContentType()}
	h["X-Admin-Next-URI"] = []string{uri}
	if step.Target != "" {
		h["X-Admin-Targeted-Application"] = []string{step.Target}
	}
	c = &cachedResponse{status: http.StatusOK, header: h, body: script}
	s.remember(r, c)
	s.expectURI = uri
	s.sentScript = script
	s.sent = s.next
	s.next++
	return c, false, ""
}

// cacheEnd records the end-of-session response (204, no Next-URI) to r.
func (s *session) cacheEnd(r *adminRequest) *cachedResponse {
	c := &cachedResponse{status: http.StatusNoContent, header: http.Header{"X-Admin-Protocol": {scp81.ProtocolValue}}}
	s.remember(r, c)
	s.expectURI = ""
	return c
}

// remember makes (r, c) the exchange a resume may repeat; earlier ones are
// forgotten.
func (s *session) remember(r *adminRequest, c *cachedResponse) {
	s.last = &exchange{path: r.path, scriptStatus: r.scriptStatus, mediaType: r.mediaType, bodySum: r.bodySum, resp: c}
}

func (s *session) lastError() string {
	if n := len(s.results); n > 0 {
		return fmt.Sprintf("script %d (%s): %s", n, s.results[n-1].Name, s.results[n-1].Error)
	}
	return "script failed"
}

// takeResults records the card's results for the script last sent. ok is
// false when the script failed; perr is a protocol error. Called with s.mu
// held.
func (s *session) takeResults(ctx context.Context, h http.Header, body []byte) (ok bool, perr error) {
	step := s.p.plan.Steps[s.sent]
	res := StepResult{Name: step.Name, Kind: step.Kind, Target: step.Target, ScriptHex: s.sentScriptHex(), Status: "failed",
		ResponseHex: hex.EncodeToString(body)}
	status := h.Get(scp81.HeaderScriptStatus)
	res.ScriptStatus = status
	if status == "" {
		status = scp81.ScriptStatusOK
	}
	if status != scp81.ScriptStatusOK {
		switch status {
		case scp81.ScriptStatusUnknown, scp81.ScriptStatusNotSD, scp81.ScriptStatusSecurity:
			res.Error = "the card did not run the script: " + status
		default:
			return false, fmt.Errorf("unknown X-Admin-Script-Status %q", status)
		}
		s.results = append(s.results, res)
		return false, nil
	}
	if want := scp81.ResponseContentType(step.ContentType()); !sameMediaType(h.Get("Content-Type"), want) {
		return false, fmt.Errorf("Content-Type %q, want %q", h.Get("Content-Type"), want)
	}
	cmdScript, _ := hex.DecodeString(res.ScriptHex)
	sc, err := expanded.ParseScript(cmdScript)
	if err != nil {
		res.Error = "internal: " + err.Error()
		s.results = append(s.results, res)
		return false, nil
	}
	resp, err := expanded.ParseResponse(body)
	if err != nil {
		res.Error = "the card's response script cannot be decoded: " + err.Error()
		s.results = append(s.results, res)
		return false, nil
	}
	out, err := expanded.Attribute(sc, resp)
	if err != nil {
		res.Error = err.Error()
		s.results = append(s.results, res)
		return false, nil
	}
	n := out.ExecutedCommands
	res.Executed = &n
	for _, cr := range out.Results {
		c := CommandResult{APDU: hex.EncodeToString(cr.APDU), Executed: cr.Executed}
		if cr.Response != nil {
			c.SW = fmt.Sprintf("%04x", cr.Response.SW)
			c.Data = hex.EncodeToString(cr.Response.Data)
		}
		res.Commands = append(res.Commands, c)
	}
	if !out.OK() {
		res.Error = outcomeError(out)
		s.results = append(s.results, res)
		return false, nil
	}
	res.Status = "ok"
	if step.Kind == KindPutKey {
		if !s.putKey.confirmsPutKey(out.Last) {
			res.Status = "failed"
			res.Error = fmt.Sprintf("the card's PUT KEY response does not confirm key set %02X with status 9000 and its key check values; the old key set stays active", step.RotateKVN)
			s.results = append(s.results, res)
			return false, nil
		}
		if err := s.m.store.ActivateKeyset(ctx, s.p.cardID, byte(step.RotateKVN), s.info.Ref.KVN, s.putKey.kids, s.putKey.revision); err != nil {
			res.Status = "failed"
			res.Error = "the card took the new key set but it could not be activated here: " + err.Error()
			s.m.logger.Error("scp81: key rotation not recorded", zap.String("card_id", s.p.cardID), zap.Int("kvn", step.RotateKVN), zap.Error(err))
			s.results = append(s.results, res)
			return false, nil
		}
		s.m.logger.Info("scp81: key set rotated", zap.String("card_id", s.p.cardID), zap.Int("kvn", step.RotateKVN))
	}
	s.results = append(s.results, res)
	return true, nil
}

func outcomeError(o *expanded.Outcome) string {
	switch {
	case o.BadFormat != nil:
		return fmt.Sprintf("the card reported a bad format (90 01 %02X) after %d command(s)", *o.BadFormat, o.ExecutedCommands)
	case o.ImmediateActionResp != nil:
		return fmt.Sprintf("immediate action response %02X", *o.ImmediateActionResp)
	case o.ScriptChainingResp != nil:
		return fmt.Sprintf("script chaining response %02X", *o.ScriptChainingResp)
	case o.Last != nil:
		return fmt.Sprintf("the card ran %d command(s); the last ended with status word %04X", o.ExecutedCommands, o.Last.SW)
	}
	return fmt.Sprintf("the card ran %d of the command(s)", o.ExecutedCommands)
}

// sentScriptHex is the script whose results are due.
func (s *session) sentScriptHex() string { return hex.EncodeToString(s.sentScript) }

// sameMediaType compares two Content-Type values as media types: type and
// subtype case-insensitively, parameters by name (case-insensitive) and
// value (quoted or not).
func sameMediaType(got, want string) bool {
	gt, gp, err1 := mime.ParseMediaType(got)
	wt, wp, err2 := mime.ParseMediaType(want)
	if err1 != nil || err2 != nil || gt != wt || len(gp) != len(wp) {
		return false
	}
	for k, v := range wp {
		if gv, ok := gp[k]; !ok || gv != v {
			return false
		}
	}
	return true
}

// mediaType normalizes a Content-Type for comparing repeated requests.
func mediaType(v string) string {
	if v == "" {
		return ""
	}
	t, p, err := mime.ParseMediaType(v)
	if err != nil {
		return "invalid:" + v
	}
	return mime.FormatMediaType(t, p)
}

// cardConfig returns the session card's settings, loaded once per session.
// Called with s.mu held.
func (s *session) cardConfig(ctx context.Context) (*CardConfig, error) {
	if s.card == nil {
		cc, err := s.m.store.CardConfig(ctx, s.p.cardID)
		if err != nil {
			return nil, err
		}
		s.card = cc
	}
	return s.card, nil
}

// materialize returns the script bytes of a step. RAM/RFM scripts always go
// in the indefinite length coding: SGP.02 2.4.4.4 requires it and TS 102 226
// recommends it for RAM/RFM over HTTPS; the card's identity format says
// nothing about its profile. A definite script from a custom plan is
// re-encoded. put_key steps are built
// now from the pending key set, ciphered under the session key set's DEK
// (same KVN, KID + 1). Called with s.mu held.
func (m *Manager) materialize(ctx context.Context, s *session, step *Step) ([]byte, error) {
	cc, err := s.cardConfig(ctx)
	if err != nil {
		return nil, err
	}
	if step.Kind != KindPutKey {
		b, err := hex.DecodeString(step.ScriptHex)
		if err != nil {
			return nil, err
		}
		sc, err := expanded.ParseScript(b)
		if err != nil {
			return nil, err
		}
		if sc.Coding != expanded.Indefinite {
			return expanded.EncodeScript(expanded.Indefinite, sc.Commands)
		}
		return b, nil
	}
	if cc.PSKSource == keystore.PSKDerived {
		// The server would go on deriving the old PSK: rotating a derived
		// PSK is a change of the derivation settings, not a PUT KEY.
		return nil, fmt.Errorf("the card's PSK is derived (%s): PUT KEY of stored keys does not apply", cc.PSKMethod)
	}
	kvn := byte(step.RotateKVN)
	keys, revision, err := m.store.PendingKeyset(ctx, s.p.cardID, kvn)
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, k := range keys {
			clear(k.Value)
		}
	}()
	if len(keys) == 0 {
		return nil, fmt.Errorf("the card has no pending key set %02X", kvn)
	}
	// The new set must hold what the card's settings use: the PSK at
	// psk_kid and its DEK at psk_kid + 1, consecutive key identifiers.
	var comps []globalplatform.PutKeyComponent
	var kcvs, kids []byte
	firstKID := keys[0].KID
	hasPSK, hasDEK := false, false
	for i, k := range keys {
		if k.KID != firstKID+byte(i) {
			return nil, fmt.Errorf("pending key set %02X: key identifiers must be consecutive", kvn)
		}
		switch {
		case k.KID == cc.PSKKID && k.Type == keystore.TypePSK:
			hasPSK = true
		case k.KID == cc.PSKKID+1 && k.Type == keystore.TypeDEK:
			hasDEK = true
		}
		comps = append(comps, globalplatform.PutKeyComponent{Type: keystore.GPKeyType(k.Algorithm), Value: k.Value})
		kids = append(kids, k.KID)
		switch k.Algorithm {
		case keystore.AlgPSK:
			kcvs = append(kcvs, globalplatform.KCVPSK(k.Value)...)
		case keystore.AlgAES:
			kcv, err := globalplatform.KCVAES(k.Value)
			if err != nil {
				return nil, err
			}
			kcvs = append(kcvs, kcv...)
		default:
			kcvs = nil
		}
	}
	if !hasPSK || !hasDEK {
		return nil, fmt.Errorf("pending key set %02X must hold the PSK at key identifier %02X and its DEK at %02X", kvn, cc.PSKKID, cc.PSKKID+1)
	}
	dekRef := keystore.KeyRef{CardID: s.p.cardID, KVN: s.info.Ref.KVN, KID: s.info.Ref.KID + 1}
	req := &globalplatform.PutKeyRequest{NewKVN: byte(step.RotateKVN), FirstKID: firstKID, Keys: comps}
	dek, err := m.psk.DEK(ctx, dekRef)
	switch {
	case err == nil:
		defer clear(dek)
		req.DEK = dek
	case errors.Is(err, keystore.ErrKeyNotExportable):
		req.Cipher = func(in []byte) ([]byte, error) { return m.psk.CipherKey(ctx, dekRef, in) }
	default:
		return nil, err
	}
	apdu, err := globalplatform.BuildPutKey(req)
	if err != nil {
		return nil, err
	}
	s.putKey = &putKeyExpect{kvn: kvn, revision: revision, kcvs: kcvs, kids: kids}
	return expanded.EncodeAPDUs(expanded.Indefinite, apdu)
}

// confirmsPutKey reports whether the card's PUT KEY response confirms the
// key set sent: status 9000 and data = the new KVN followed by the key check
// value of every key, as the command carried them (GP Card Specification
// 11.8.3).
func (x *putKeyExpect) confirmsPutKey(last *expanded.RAPDU) bool {
	if x == nil || last == nil || last.SW != 0x9000 || len(x.kcvs) == 0 {
		return false
	}
	return bytes.Equal(last.Data, append([]byte{x.kvn}, x.kcvs...))
}

// protocolError fails the session, answers 400 and closes the connection.
// Called with s.mu held; releases it.
func (s *session) protocolError(w http.ResponseWriter, why string) {
	errText := "protocol error: " + why
	done := s.markDone("failed", errText)
	s.mu.Unlock()
	w.Header()["X-Admin-Protocol"] = []string{scp81.ProtocolValue}
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusBadRequest)
	if done {
		s.afterFinish("failed", errText, false)
	}
}

func writeEnd(w http.ResponseWriter, code int) {
	if code != http.StatusNoContent {
		w.Header().Set("Connection", "close")
	}
	w.Header()["X-Admin-Protocol"] = []string{scp81.ProtocolValue}
	w.WriteHeader(code)
}

// writeCached writes a response; a script body goes chunked (header first,
// flushed, then the body), as SGP.02 2.4.4 requires.
func writeCached(w http.ResponseWriter, c *cachedResponse) {
	for k, v := range c.header {
		w.Header()[k] = v
	}
	w.WriteHeader(c.status)
	if len(c.body) == 0 {
		return
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	_, _ = w.Write(c.body)
}
