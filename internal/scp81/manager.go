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
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/pkg/scp81"
)

// Publisher publishes card events (the executor's card-events channel).
type Publisher interface {
	Publish(ctx context.Context, key string, message interface{}) (*pipeline.PublishFuture, error)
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

	mu       sync.Mutex
	pending  map[string]*pending   // trigger sent, by card ID
	sessions map[string]*session   // connected or interrupted, by card ID
	plans    map[string]*planEntry // by campaign ID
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
}

// NewManager creates the manager.
func NewManager(cfg *Config, db *gorm.DB, keys *keystore.Store, psk keystore.PSKProvider, events Publisher, logger *zap.Logger) *Manager {
	return &Manager{cfg: cfg, store: NewStore(db, keys), psk: psk, events: events, logger: logger,
		pending: map[string]*pending{}, sessions: map[string]*session{}, plans: map[string]*planEntry{}}
}

// Store returns the manager's store (for the API).
func (m *Manager) Store() *Store { return m.store }

// Config returns the configuration.
func (m *Manager) Config() *Config { return m.cfg }

// Run serves key.sock and admin.sock until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	keyLn, err := listenUnix(m.cfg.SocketDir, "key.sock")
	if err != nil {
		return fmt.Errorf("scp81: key socket: %w", err)
	}
	adminLn, err := listenUnix(m.cfg.SocketDir, "admin.sock")
	if err != nil {
		_ = keyLn.Close()
		return fmt.Errorf("scp81: admin socket: %w", err)
	}
	ks := &KeyService{psk: m.psk, tickets: &m.tickets, uid: m.cfg.SidecarUID, logger: m.logger, onHandshakeFailure: m.handshakeFailed}
	al := newAdminListener(adminLn, &m.tickets, m.cfg.SidecarUID, m.logger)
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
// the session).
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
	defer m.mu.Unlock()
	if old := m.sessions[cardID]; old != nil {
		old.abandon("replaced by a new trigger")
		delete(m.sessions, cardID)
	}
	if _, ok := m.pending[cardID]; !ok && len(m.pending)+len(m.sessions) >= m.cfg.MaxSessions {
		return nil, fmt.Errorf("scp81: %d admin sessions already pending or open", m.cfg.MaxSessions)
	}
	m.pending[cardID] = &pending{campaignID: campaignID, cardID: cardID, msgID: msgID, attempt: attempt + 1, plan: plan, created: time.Now()}
	return trig, nil
}

// Release implements the executor's SCP81 hook: the card is final in the
// campaign (or the campaign stopped), so its pending or open session goes.
func (m *Manager) Release(campaignID, cardID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p := m.pending[cardID]; p != nil && p.campaignID == campaignID {
		delete(m.pending, cardID)
	}
	if s := m.sessions[cardID]; s != nil && s.p.campaignID == campaignID {
		s.abandon("released by the campaign")
		delete(m.sessions, cardID)
	}
}

// handshakeFailed: a card failed TLS with a known key. A pending session
// (or an interrupted one trying to resume) fails; the executor retries with
// a new trigger if attempts are left.
func (m *Manager) handshakeFailed(ref keystore.KeyRef, reason string) {
	detail := "the TLS handshake failed (" + reason + ")"
	m.mu.Lock()
	s := m.sessions[ref.CardID]
	if s != nil && s.connID == 0 {
		m.mu.Unlock()
		s.finish("failed", detail+" while resuming", true)
		return
	}
	p := m.pending[ref.CardID]
	if p != nil {
		delete(m.pending, ref.CardID)
	}
	m.mu.Unlock()
	if p != nil {
		m.publish(p, "", EventSessionFinished, false, true, detail)
	}
}

// connClosed: a connection ended. An open session on it waits ResumeWindow
// for the card to come back with X-Admin-Resume, then fails (retryable).
func (m *Manager) connClosed(ci *ConnInfo) {
	m.mu.Lock()
	s := m.sessions[ci.Ref.CardID]
	m.mu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.connID != ci.ID || s.done {
		return
	}
	s.connID = 0
	s.state = "interrupted"
	s.resumeTimer = time.AfterFunc(m.cfg.ResumeWindow, func() {
		s.finish("failed", fmt.Sprintf("the connection dropped and the card did not resume within %s", m.cfg.ResumeWindow), true)
	})
	go s.persist(false)
	m.logger.Info("scp81: session interrupted", zap.String("session_id", s.id), zap.String("card_id", s.p.cardID))
}

func (m *Manager) publish(p *pending, sessionID, typ string, ok, retryable bool, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := m.events.Publish(ctx, p.cardID, pipeline.CardEvent{
		Type: typ, EventID: uuid.New().String(), CardID: p.cardID, CampaignID: p.campaignID, MsgID: p.msgID,
		SessionID: sessionID, SessionOK: ok, Retryable: retryable, Detail: detail, Timestamp: time.Now(),
	}); err != nil {
		m.logger.Warn("scp81: publish card event", zap.String("type", typ), zap.Error(err))
	}
}

// session is one admin session: one or more TLS connections (resume) that
// run the plan's scripts in order.
type session struct {
	m       *Manager
	id      string
	p       *pending
	started time.Time
	agentID string

	mu          sync.Mutex
	info        *ConnInfo
	connID      uint64 // connection carrying the session; 0 while interrupted
	postsOnConn int
	state       string // connected | interrupted | completed | failed
	done        bool
	next        int // next script to send
	sent        int // script whose results are due, -1 before the first
	expectURI   string
	sentScript  []byte
	answered    map[string]*cachedResponse // by request URI, for resume replay
	results     []StepResult
	resumes     int
	errText     string
	resumeTimer *time.Timer
	deadline    *time.Timer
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
		state: "connected", sent: -1, answered: map[string]*cachedResponse{}}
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
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done, s.state, s.errText = true, status, errText
	s.stopTimers()
	s.mu.Unlock()
	m := s.m
	m.mu.Lock()
	if m.sessions[s.p.cardID] == s {
		delete(m.sessions, s.p.cardID)
	}
	m.mu.Unlock()
	s.persist(true)
	m.publish(s.p, s.id, EventSessionFinished, status == "completed", retryable && status != "completed", errText)
	lvl := m.logger.Info
	if status != "completed" {
		lvl = m.logger.Warn
	}
	lvl("scp81: session "+status, zap.String("session_id", s.id), zap.String("card_id", s.p.cardID),
		zap.String("campaign_id", s.p.campaignID), zap.Int("scripts", len(s.results)), zap.String("reason", errText))
}

// abandon ends the session without an executor event (the executor already
// moved on). Called with Manager.mu held.
func (s *session) abandon(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return
	}
	s.done, s.state, s.errText = true, "failed", reason
	s.stopTimers()
	go s.persist(true)
}

func (s *session) stopTimers() {
	if s.resumeTimer != nil {
		s.resumeTimer.Stop()
	}
	if s.deadline != nil {
		s.deadline.Stop()
	}
}

func (s *session) persist(finished bool) {
	s.mu.Lock()
	status, resumes, errText := s.state, s.resumes, s.errText
	results := append([]StepResult(nil), s.results...)
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.m.store.updateSession(ctx, s.id, status, resumes, results, errText, finished); err != nil {
		s.m.logger.Warn("scp81: save session", zap.String("session_id", s.id), zap.Error(err))
	}
}
