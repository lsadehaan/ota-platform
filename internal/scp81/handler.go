package scp81

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

// ServeHTTP handles the card's POSTs (Amendment B 3.4, 3.5; SGP.02 2.4.4).
//
//   - First POST to AdminPath, no body: the first script (200) or, with
//     nothing to do, 204 without X-Admin-Next-URI (end of session).
//   - POST to the last X-Admin-Next-URI with the results: the next script,
//     or 204 to end; a failed script also ends the session.
//   - X-Admin-Resume: true on the first POST of a new connection continues
//     an interrupted session; a POST to a URI already answered gets the same
//     response again (idempotent replay), and only as such a resume.
//   - Wrong X-Admin-Protocol, Content-Type or URI: 400 and the connection
//     closes; the session fails.
//   - Another connection for a card that has one open: 409, closed.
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
	resume := strings.EqualFold(strings.TrimSpace(r.Header.Get(scp81.HeaderResume)), "true")
	path := r.URL.Path
	log := m.logger.With(zap.String("card_id", ci.Ref.CardID), zap.Uint64("conn", ci.ID), zap.String("uri", path))

	if path != m.cfg.AdminPath && !strings.HasPrefix(path, m.cfg.AdminPath+"/") {
		// Not a URI this server hands out: a client error, whether or not a
		// session waits (G8 ras_rejects_unexpected_uri).
		log.Info("scp81: request to a URI outside the admin path")
		writeEnd(w, http.StatusBadRequest)
		return
	}
	s, code, why := m.sessionFor(r.Context(), ci, path, resume, r.Header.Get(scp81.HeaderFrom))
	if s == nil {
		log.Info("scp81: no session for request", zap.Int("status", code), zap.String("reason", why))
		writeEnd(w, code)
		return
	}
	if r.Header.Get(scp81.HeaderProtocol) != scp81.ProtocolValue {
		s.protocolError(w, "X-Admin-Protocol is not "+scp81.ProtocolValue)
		return
	}

	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		writeEnd(w, http.StatusNoContent)
		return
	}
	s.postsOnConn++
	if resume && s.postsOnConn > 1 {
		s.mu.Unlock()
		s.protocolError(w, "X-Admin-Resume on a request that is not the first of its connection")
		return
	}
	if c, ok := s.answered[path]; ok {
		if !resume || s.postsOnConn != 1 {
			s.mu.Unlock()
			s.protocolError(w, "repeated request without X-Admin-Resume")
			return
		}
		s.mu.Unlock()
		log.Info("scp81: resumed request replayed", zap.String("session_id", s.id))
		writeCached(w, c)
		return
	}
	switch {
	case s.sent < 0:
		if path != m.cfg.AdminPath || len(body) != 0 {
			s.mu.Unlock()
			s.protocolError(w, "the first request must be an empty POST to "+m.cfg.AdminPath)
			return
		}
	case path == s.expectURI:
		ok, perr := s.takeResults(r.Context(), r.Header, body)
		if perr != nil {
			s.mu.Unlock()
			s.protocolError(w, perr.Error())
			return
		}
		if !ok {
			c := s.cacheEnd(path)
			s.mu.Unlock()
			writeCached(w, c)
			s.finish("failed", s.lastError(), false)
			return
		}
	default:
		s.mu.Unlock()
		s.protocolError(w, "request to an unknown URI")
		return
	}
	c, finished, failure := s.nextResponse(r.Context(), path)
	s.mu.Unlock()
	writeCached(w, c)
	switch {
	case failure != "":
		s.finish("failed", failure, false)
	case finished:
		s.finish("completed", "", false)
	}
}

// sessionFor finds or starts the session of the request's card.
func (m *Manager) sessionFor(ctx context.Context, ci *ConnInfo, path string, resume bool, from string) (*session, int, string) {
	card := ci.Ref.CardID
	m.mu.Lock()
	s := m.sessions[card]
	if s != nil {
		s.mu.Lock()
		switch {
		case s.connID == ci.ID:
			s.mu.Unlock()
			m.mu.Unlock()
			return s, 0, ""
		case resume:
			// A resume on a new TLS connection (authenticated with the card's
			// key) takes the session over, also before the old connection's
			// close was seen: the card only resumes after losing it. Requests
			// still arriving on the old connection then get 409.
			if s.connID != 0 {
				m.logger.Info("scp81: resume takes over a connection not yet seen closed", zap.String("session_id", s.id))
			}
			s.connID, s.info, s.postsOnConn, s.state = ci.ID, ci, 0, "connected"
			s.resumes++
			if s.resumeTimer != nil {
				s.resumeTimer.Stop()
			}
			s.mu.Unlock()
			m.mu.Unlock()
			go s.persist(false)
			m.logger.Info("scp81: session resumed", zap.String("session_id", s.id), zap.String("card_id", card))
			return s, 0, ""
		case s.connID != 0:
			s.mu.Unlock()
			m.mu.Unlock()
			return nil, http.StatusConflict, "the card already has an admin session open"
		case path == m.cfg.AdminPath:
			// A fresh first POST after an interruption: restart the plan
			// (Amendment B 3.5 lets the server continue or restart).
			s.mu.Unlock()
			s.abandon("restarted by the card")
			delete(m.sessions, card)
			ns := m.newSession(s.p, ci, from)
			m.sessions[card] = ns
			m.mu.Unlock()
			m.startSession(ctx, ns, false)
			return ns, 0, ""
		default:
			s.mu.Unlock()
			m.mu.Unlock()
			return nil, http.StatusBadRequest, "request without X-Admin-Resume on an interrupted session"
		}
	}
	p := m.pending[card]
	if p == nil {
		m.mu.Unlock()
		return nil, http.StatusNoContent, "no admin session is waiting for this card"
	}
	if path != m.cfg.AdminPath || resume {
		m.mu.Unlock()
		return nil, http.StatusNoContent, "not a first request"
	}
	delete(m.pending, card)
	ns := m.newSession(p, ci, from)
	m.sessions[card] = ns
	m.mu.Unlock()
	m.startSession(ctx, ns, true)
	return ns, 0, ""
}

func (m *Manager) startSession(ctx context.Context, s *session, announce bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := m.store.insertSession(ctx, s); err != nil {
		m.logger.Warn("scp81: record session", zap.Error(err))
	}
	if announce {
		m.publish(s.p, s.id, EventSessionStarted, false, false, "")
	}
	m.logger.Info("scp81: session started", zap.String("session_id", s.id), zap.String("card_id", s.p.cardID),
		zap.String("campaign_id", s.p.campaignID), zap.String("key", s.info.Ref.String()),
		zap.String("cipher", s.info.Cipher), zap.Int("mfl", s.info.MFL), zap.String("agent_id", s.agentID))
}

// nextResponse prepares the response to path: the next script or the end.
// Called with s.mu held. failure is set when the server could not build a
// script (the session ends).
func (s *session) nextResponse(ctx context.Context, path string) (c *cachedResponse, finished bool, failure string) {
	if s.next >= len(s.p.plan.Steps) {
		return s.cacheEnd(path), true, ""
	}
	step := s.p.plan.Steps[s.next]
	script, err := s.m.materialize(ctx, s, &step)
	if err != nil {
		s.results = append(s.results, StepResult{Name: step.Name, Kind: step.Kind, Target: step.Target, Status: "failed", Error: err.Error()})
		return s.cacheEnd(path), false, "script " + fmt.Sprint(s.next+1) + ": " + err.Error()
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
	s.answered[path] = c
	s.expectURI = uri
	s.sentScript = script
	s.sent = s.next
	s.next++
	return c, false, ""
}

// cacheEnd records the end-of-session response (204, no Next-URI) for path.
func (s *session) cacheEnd(path string) *cachedResponse {
	c := &cachedResponse{status: http.StatusNoContent, header: http.Header{"X-Admin-Protocol": {scp81.ProtocolValue}}}
	s.answered[path] = c
	s.expectURI = ""
	return c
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
		if err := s.m.store.ActivateKeyset(ctx, s.p.cardID, byte(step.RotateKVN), s.info.Ref.KVN); err != nil {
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

func sameMediaType(got, want string) bool {
	norm := func(v string) string { return strings.ToLower(strings.ReplaceAll(v, " ", "")) }
	return norm(got) == norm(want)
}

// materialize returns the script bytes of a step; put_key steps are built
// now from the pending key set, ciphered under the session key set's DEK
// (same KVN, KID + 1).
func (m *Manager) materialize(ctx context.Context, s *session, step *Step) ([]byte, error) {
	if step.Kind != KindPutKey {
		return hex.DecodeString(step.ScriptHex)
	}
	keys, err := m.store.PendingKeyset(ctx, s.p.cardID, byte(step.RotateKVN))
	if err != nil {
		return nil, err
	}
	defer func() {
		for _, k := range keys {
			clear(k.Value)
		}
	}()
	var comps []globalplatform.PutKeyComponent
	var firstKID byte
	for i, k := range keys {
		if i == 0 {
			firstKID = k.KID
		} else if k.KID != firstKID+byte(i) {
			return nil, fmt.Errorf("pending key set %02X: key identifiers must be consecutive", step.RotateKVN)
		}
		comps = append(comps, globalplatform.PutKeyComponent{Type: keystore.GPKeyType(k.Algorithm), Value: k.Value})
	}
	if len(comps) == 0 {
		return nil, fmt.Errorf("the card has no pending key set %02X", step.RotateKVN)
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
	return expanded.EncodeAPDUs(expanded.Indefinite, apdu)
}

// protocolError answers 400, closes the connection and fails the session.
func (s *session) protocolError(w http.ResponseWriter, why string) {
	w.Header()["X-Admin-Protocol"] = []string{scp81.ProtocolValue}
	w.Header().Set("Connection", "close")
	w.WriteHeader(http.StatusBadRequest)
	s.finish("failed", "protocol error: "+why, false)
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
