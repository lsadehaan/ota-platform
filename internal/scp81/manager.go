package scp81

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cluster"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/pkg/scp81"
)

// Publisher publishes card events (the executor's card-events channel).
type Publisher interface {
	Publish(ctx context.Context, message interface{}) error
}

// Card event types the manager publishes. MsgID is the trigger MT.
const (
	EventSessionStarted  = "card.session_started"
	EventSessionFinished = "card.session_finished"
)

// Manager runs the server side of SCP81: triggers, sessions, key service.
type Manager struct {
	cfg    *Config
	store  *Store
	psk    keystore.PSKProvider
	events Publisher
	logger *zap.Logger

	tickets ticketTable
	peers   *cluster.Peers                // nil: no other engines
	admin   atomic.Pointer[adminListener] // set while Run runs

	// mu guards the maps. Lock order: session.mu, then mu; mu is never held
	// while waiting for a session's lock.
	mu       sync.Mutex
	waiting  waiting             // trigger sent, not connected (waiting.go)
	sessions map[string]*session // connected or interrupted, by card ID
	// ending counts, by card ID, the sessions whose end the executor has not
	// taken yet.
	ending map[string]int
	plans  map[string]*planEntry // by campaign ID
	// Places for triggers and sessions (places.go).
	admitted map[string]struct{}   // about to be sent a trigger, by card ID
	line     []waitingCard         // waiting for a place
	called   map[string]calledCard // called from the line, a place is kept, by card ID
	running  func(ctx context.Context, campaignID string) bool
	waited   func(ctx context.Context, cardID string) *Waited
	released released // cards whose trigger is used up (waiting.go)
	enter    func(cardID string) (leave func(), ok bool)
	fence    func(tx *gorm.DB, cardID string) error
}

type planEntry struct {
	plan   *Plan
	loaded time.Time
}

type pending struct {
	campaignID, cardID, msgID string
	attempt                   int
	plan                      *Plan
	created                   time.Time
	failedHandshakes          int // TLS handshakes with the card's key that failed (telemetry)
	stage                     stage
}

// NewManager creates the manager.
func NewManager(cfg *Config, db *gorm.DB, keys *keystore.Store, psk keystore.PSKProvider, events Publisher, logger *zap.Logger) *Manager {
	return &Manager{cfg: cfg, store: NewStore(db, keys), psk: psk, events: events, logger: logger,
		waiting: newWaiting(), sessions: map[string]*session{}, ending: map[string]int{}, plans: map[string]*planEntry{},
		admitted: map[string]struct{}{}, called: map[string]calledCard{},
		running:  func(context.Context, string) bool { return true },
		waited:   func(context.Context, string) *Waited { return nil },
		fence:    func(*gorm.DB, string) error { return nil },
		released: newReleased(), enter: func(string) (func(), bool) { return func() {}, true }}
}

// Store returns the manager's store (for the API).
func (m *Manager) Store() *Store { return m.store }

// Config returns the configuration.
func (m *Manager) Config() *Config { return m.cfg }

// Run serves key.sock and admin.sock until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	keyLn, err := listenUnix(m.cfg.SocketDir, "key.sock", m.cfg.SocketGID)
	if err != nil {
		return fmt.Errorf("scp81: key socket: %w", err)
	}
	adminLn, err := listenUnix(m.cfg.SocketDir, "admin.sock", m.cfg.SocketGID)
	if err != nil {
		_ = keyLn.Close()
		return fmt.Errorf("scp81: admin socket: %w", err)
	}
	ks := &KeyService{psk: m.psk, tickets: &m.tickets, uid: m.cfg.SidecarUID, logger: m.logger,
		onHandshakeFailure: m.handshakeFailed, onConnFailure: m.connTLSFailed}
	al := newAdminListener(adminLn, &m.tickets, m.cfg.SidecarUID, m.passOn, m.logger)
	m.admin.Store(al)
	srv := &http.Server{
		Handler:           m,
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    16 << 10,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if ic, ok := c.(*infoConn); ok {
				return context.WithValue(ctx, connInfoKey{}, ic.info)
			}
			return ctx
		},
		ConnState: func(c net.Conn, st http.ConnState) {
			if ic, ok := c.(*infoConn); ok && (st == http.StateClosed || st == http.StateHijacked) {
				m.connClosed(ic.info)
			}
		},
		ErrorLog: zap.NewStdLog(m.logger.Named("scp81-http")),
	}
	go m.callLine(ctx)
	errc := make(chan error, 2)
	go func() { errc <- ks.Serve(ctx, keyLn) }()
	go func() {
		if err := srv.Serve(al); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			errc <- err
			return
		}
		errc <- nil
	}()
	m.logger.Info("scp81: admin server listening", zap.String("socket_dir", m.cfg.SocketDir), zap.String("admin_path", m.cfg.AdminPath))
	<-ctx.Done()
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	_ = al.Close()
	return nil
}

func (m *Manager) planFor(ctx context.Context, campaignID string) (*Plan, error) {
	m.mu.Lock()
	e := m.plans[campaignID]
	m.mu.Unlock()
	if e != nil && time.Since(e.loaded) < time.Hour {
		return e.plan, nil
	}
	p, err := m.store.PlanFor(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.plans[campaignID] = &planEntry{plan: p, loaded: time.Now()}
	m.mu.Unlock()
	return p, nil
}

// BuildTrigger returns the administration session triggering parameters for
// a card (Amendment B Table 3-3).
func (m *Manager) BuildTrigger(ctx context.Context, cardID string) ([]byte, *CardConfig, error) {
	cc, err := m.store.CardConfig(ctx, cardID)
	if err != nil {
		return nil, nil, err
	}
	identity, err := cc.Identity(cc.KVN)
	if err != nil {
		return nil, nil, err
	}
	ep := cc.Endpoint
	if cc.Source == "" {
		host := ep.Host
		ep = m.cfg.Endpoint
		if host != "" {
			ep.Host = host
		}
	}
	t := &scp81.Trigger{
		Security: &scp81.Security{Identity: identity, KVN: cc.KVN, KID: cc.PSKKID},
		HTTP:     &scp81.HTTPPost{Host: ep.Host, URI: m.cfg.AdminPath},
	}
	if ep.IP.IsValid() {
		conn := &scp81.Connection{BearerType: m.cfg.BearerType, BearerParams: m.cfg.BearerParams, BufferSize: m.cfg.BufferSize,
			Transport: scp81.TransportTCPClient, Port: ep.Port, Address: ep.IP}
		if m.cfg.APN != "" {
			if conn.NetworkAccessName, err = scp81.EncodeAPN(m.cfg.APN); err != nil {
				return nil, nil, err
			}
		}
		t.Connection = conn
	}
	if m.cfg.SendAgentID && cc.IdentityFormat == scp81.IdentityFormatSGP02 {
		t.HTTP.AgentID = scp81.AgentID(cc.EID, cc.SDAID)
	}
	if m.cfg.RetryCounter > 0 {
		d := m.cfg.RetryDelay
		t.Retry = &scp81.Retry{Counter: m.cfg.RetryCounter, Hours: int(d / time.Hour), Minutes: int(d/time.Minute) % 60, Seconds: int(d/time.Second) % 60}
	}
	b, err := t.Encode()
	return b, cc, err
}

// PrepareTrigger implements the executor's SCP81 hook: the trigger for the
// card and a pending session waiting for its connection. A session of the
// card still open (a retry after a timeout) is dropped: a retry is a new
// trigger, never a continuation (Amendment B 3.5: a TLS failure discards
// the session). The card has a place (Admit).
func (m *Manager) PrepareTrigger(ctx context.Context, campaignID, cardID, msgID string, attempt int) ([]byte, error) {
	plan, err := m.planFor(ctx, campaignID)
	if err != nil {
		return nil, err
	}
	trig, _, err := m.BuildTrigger(ctx, cardID)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	old := m.sessions[cardID]
	delete(m.sessions, cardID)
	m.released.drop(cardID)
	m.waiting.add(&pending{campaignID: campaignID, cardID: cardID, msgID: msgID, attempt: attempt + 1, plan: plan, created: time.Now()})
	m.mu.Unlock()
	if old != nil {
		old.abandon("replaced by a new trigger")
	}
	return trig, nil
}

// Release implements the executor's SCP81 hook: the card is final in the
// campaign or gets another trigger, so its pending or open session goes.
func (m *Manager) Release(campaignID, cardID string) {
	m.mu.Lock()
	m.released.add(cardID)
	if p := m.waiting.byCard[cardID]; p != nil && p.campaignID == campaignID {
		m.waiting.drop(cardID)
	}
	s := m.sessions[cardID]
	if s != nil && s.p.campaignID == campaignID {
		delete(m.sessions, cardID)
	} else {
		s = nil
	}
	m.mu.Unlock()
	if s != nil {
		s.abandon("released by the campaign")
	}
}

// handshakeFailed: a TLS handshake with a known identity failed. Whoever
// sent the identity never proved the key, so this is telemetry only: the
// card's pending or interrupted session is left alone (an unauthenticated
// client must not be able to fail it). A card that really holds a wrong key
// runs into the executor's session timeout, which retries with a new
// trigger.
func (m *Manager) handshakeFailed(ref keystore.KeyRef, reason string) {
	m.mu.Lock()
	n := 0
	if p := m.waiting.byCard[ref.CardID]; p != nil {
		p.failedHandshakes++
		n = p.failedHandshakes
	}
	m.mu.Unlock()
	m.logger.Warn("scp81: TLS handshake with the card's key failed; session left waiting",
		zap.String("key", ref.String()), zap.String("reason", reason), zap.Int("failures_since_trigger", n))
}

// connTLSFailed: the terminator reports that an authenticated connection
// ended with a fatal TLS error (bad record MAC, decode error, a fatal alert
// from the card), as opposed to a transport loss. Amendment B 3.3.1 and
// 3.3.4: a TLS failure ends administration; only a communication breakdown
// may be resumed. The session on that connection fails (retryable: a new
// trigger runs a new session). The report comes from the terminator's uid
// over key.sock, for a ticket of an established connection.
func (m *Manager) connTLSFailed(ci *ConnInfo, reason string) {
	if ci.owner != "" {
		m.passOnEnd(ci, reason)
		return
	}
	// Sticky first: a session this connection would attach to later
	// (buffered plaintext) or its close are checked against it.
	ci.setTLSFailure(reason)
	m.mu.Lock()
	s := m.sessions[ci.Ref.CardID]
	m.mu.Unlock()
	if s == nil {
		return
	}
	detail := "the TLS connection failed (" + reason + ")"
	s.mu.Lock()
	if s.connID != ci.ID && (s.connID != 0 || s.lastConnID != ci.ID) {
		s.mu.Unlock()
		return
	}
	done := s.markDone("failed", detail)
	s.mu.Unlock()
	if done {
		s.afterFinish("failed", detail, true)
	}
}

// connClosed: a connection ended. An open session on it waits ResumeWindow
// for the card to come back with X-Admin-Resume, then fails (retryable).
func (m *Manager) connClosed(ci *ConnInfo) {
	m.tickets.unbind(ci)
	m.mu.Lock()
	s := m.sessions[ci.Ref.CardID]
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.connID != ci.ID || s.done {
		s.mu.Unlock()
		return
	}
	if reason := ci.tlsFailure(); reason != "" {
		// Not a transport loss: no resume (Amendment B 3.3.1, 3.3.4).
		detail := "the TLS connection failed (" + reason + ")"
		done := s.markDone("failed", detail)
		s.mu.Unlock()
		if done {
			s.afterFinish("failed", detail, true)
		}
		return
	}
	defer s.mu.Unlock()
	s.connID, s.lastConnID = 0, ci.ID
	s.state = "interrupted"
	s.interruption++
	gen := s.interruption
	s.resumeTimer = time.AfterFunc(m.cfg.ResumeWindow, func() { s.resumeExpired(gen) })
	go s.persist()
	m.logger.Info("scp81: session interrupted", zap.String("session_id", s.id), zap.String("card_id", s.p.cardID))
}

// resumeExpired fails the session when interruption gen is still the
// current one. A resume (or a later interruption) changes the generation,
// so a timer whose Stop came too late (its callback already waiting for
// s.mu) does nothing.
func (s *session) resumeExpired(gen uint64) {
	errText := fmt.Sprintf("the connection dropped and the card did not resume within %s", s.m.cfg.ResumeWindow)
	s.mu.Lock()
	if s.interruption != gen || s.connID != 0 {
		s.mu.Unlock()
		return
	}
	done := s.markDone("failed", errText)
	s.mu.Unlock()
	if done {
		s.afterFinish("failed", errText, true)
	}
}

func (m *Manager) publish(p *pending, sessionID, typ string, ok, retryable bool, detail string, taken chan<- bool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := m.events.Publish(ctx, pipeline.CardEvent{
		Type: typ, EventID: uuid.New().String(), CardID: p.cardID, CampaignID: p.campaignID, MsgID: p.msgID,
		SessionID: sessionID, SessionOK: ok, Retryable: retryable, Detail: detail, Timestamp: time.Now(), Taken: taken,
	}); err != nil {
		m.logger.Warn("scp81: publish card event", zap.String("type", typ), zap.Error(err))
		return false
	}
	return true
}

// session is one admin session: one or more TLS connections (resume) that
// run the plan's scripts in order.
type session struct {
	m       *Manager
	id      string
	p       *pending
	started time.Time
	agentID string

	mu           sync.Mutex
	info         *ConnInfo
	connID       uint64 // connection carrying the session; 0 while interrupted
	lastConnID   uint64 // the connection that carried it before the interruption
	interruption uint64 // generation: bumped on every interruption and resume
	postsOnConn  int
	state        string // connected | interrupted | completed | failed
	done         bool
	next         int // next script to send
	sent         int // script whose results are due, -1 before the first
	expectURI    string
	sentScript   []byte
	last         *exchange // the last request answered, for resume replay
	putKey       *putKeyExpect
	card         *CardConfig // the card's settings, loaded with the first script
	results      []StepResult
	resumes      int
	errText      string
	resumeTimer  *time.Timer
	deadline     *time.Timer
	persistSeq   uint64 // snapshots taken, in state order

	writeMu sync.Mutex // serializes session row writes
	written uint64     // the latest snapshot written
}

// putKeyExpect is what a PUT KEY script delivered: the pending key set's
// revision (activated only if unchanged) and the card's expected answer.
type putKeyExpect struct {
	kvn      byte
	revision string
	kcvs     []byte // KCV of each key, in order
	kids     []byte // the key identifiers sent
}

type cachedResponse struct {
	status int
	header http.Header
	body   []byte
}

// StepResult is the outcome of one script, as stored and shown by the API.
type StepResult struct {
	Name         string          `json:"name"`
	Kind         string          `json:"kind"`
	Target       string          `json:"target,omitempty"`
	ScriptHex    string          `json:"script_hex,omitempty"`
	Status       string          `json:"status"` // ok | failed
	ScriptStatus string          `json:"script_status,omitempty"`
	ResponseHex  string          `json:"response_hex,omitempty"`
	Executed     *int            `json:"executed_commands,omitempty"`
	Commands     []CommandResult `json:"commands,omitempty"`
	Error        string          `json:"error,omitempty"`
}

// CommandResult is one C-APDU and the R-APDU attributed to it.
type CommandResult struct {
	APDU     string `json:"apdu_hex"`
	Executed bool   `json:"executed"`
	SW       string `json:"sw,omitempty"`
	Data     string `json:"data_hex,omitempty"`
}

func (m *Manager) newSession(p *pending, ci *ConnInfo, agentID string) *session {
	s := &session{m: m, id: uuid.New().String(), p: p, started: time.Now(), agentID: agentID, info: ci, connID: ci.ID,
		state: "connected", sent: -1}
	s.deadline = time.AfterFunc(m.cfg.SessionTimeout, func() {
		s.finish("failed", fmt.Sprintf("the session did not finish within %s", m.cfg.SessionTimeout), true)
	})
	return s
}

// nextURI returns a fresh, unguessable Next-URI for a script.
func (s *session) nextURI() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s/%s/%d-%s", s.m.cfg.AdminPath, s.id[:8], s.next+1, hex.EncodeToString(b[:]))
}

// finish ends the session and tells the executor. retryable: a new trigger
// may help (TLS or transport trouble), as opposed to a script the card
// refused.
func (s *session) finish(status, errText string, retryable bool) {
	s.mu.Lock()
	done := s.markDone(status, errText)
	s.mu.Unlock()
	if done {
		s.afterFinish(status, errText, retryable)
	}
}

// markDone ends the session's state machine; false if it had already ended.
// Called with s.mu held; the caller then runs afterFinish without it.
func (s *session) markDone(status, errText string) bool {
	if s.done {
		return false
	}
	s.done, s.state, s.errText = true, status, errText
	s.stopTimers()
	return true
}

// afterFinish removes a finished session, saves it and tells the executor.
func (s *session) afterFinish(status, errText string, retryable bool) {
	m := s.m
	m.mu.Lock()
	if m.sessions[s.p.cardID] == s {
		delete(m.sessions, s.p.cardID)
	}
	m.ending[s.p.cardID]++
	m.mu.Unlock()
	s.persist()
	taken := make(chan bool, 1)
	if m.publish(s.p, s.id, EventSessionFinished, status == "completed", retryable && status != "completed", errText, taken) {
		go func() {
			<-taken // from here on the executor keeps the card
			m.ended(s.p.cardID)
		}()
	} else {
		m.ended(s.p.cardID)
	}
	lvl := m.logger.Info
	if status != "completed" {
		lvl = m.logger.Warn
	}
	lvl("scp81: session "+status, zap.String("session_id", s.id), zap.String("card_id", s.p.cardID),
		zap.String("campaign_id", s.p.campaignID), zap.Int("scripts", len(s.results)), zap.String("reason", errText))
}

func (m *Manager) ended(cardID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ending[cardID]--; m.ending[cardID] == 0 {
		delete(m.ending, cardID)
	}
}

// abandon ends the session without an executor event (the executor already
// moved on). The caller has removed it from Manager.sessions and does not
// hold Manager.mu.
func (s *session) abandon(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.abandonLocked(reason)
}

// abandonLocked is abandon with s.mu held.
func (s *session) abandonLocked(reason string) {
	if s.done {
		return
	}
	s.done, s.state, s.errText = true, "failed", reason
	s.stopTimers()
	go s.persist()
}

func (s *session) stopTimers() {
	if s.resumeTimer != nil {
		s.resumeTimer.Stop()
	}
	if s.deadline != nil {
		s.deadline.Stop()
	}
}

// persist writes the session row from a snapshot of its state. Snapshots
// are numbered under s.mu and written in order: one taken earlier that
// arrives late (an "interrupted" after the final state) is skipped.
func (s *session) persist() {
	s.mu.Lock()
	s.persistSeq++
	seq := s.persistSeq
	status, resumes, errText, finished := s.state, s.resumes, s.errText, s.done
	results := append([]StepResult(nil), s.results...)
	s.mu.Unlock()
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if seq < s.written {
		return
	}
	s.written = seq
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.m.store.updateSession(ctx, s.id, status, resumes, results, errText, finished); err != nil {
		s.m.logger.Warn("scp81: save session", zap.String("session_id", s.id), zap.Error(err))
	}
}
