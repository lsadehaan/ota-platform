package scp81

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/scp81"
)

// Key service protocol, one request per connection on key.sock (the
// terminator's psk_server_callback):
//
//	-> PSK <identity as hex>\n
//	<- OK <ticket> <psk as hex>\n      known identity
//	<- NO\n                            unknown identity: abort the handshake
//
//	-> FAIL <ticket> <reason>\n        handshake with that key failed
//	<- OK\n                            (telemetry only: the peer never proved the key)
//
//	-> END <ticket> <reason>\n         an established connection (its ticket
//	<- OK\n                            already claimed by admin.sock) ended with
//	                                   a fatal TLS error, sent before the
//	                                   terminator closes its admin.sock side
//
// The ticket (16 random bytes, hex) names the key lookup; the terminator
// sends it in the admin socket header, and the admin server accepts a
// connection only for a ticket it issued, once. So the plaintext side never
// trusts a card identity from the terminator, only its own lookup.

const (
	maxIdentityLen = 255
	ticketTTL      = 2 * time.Minute
	maxTickets     = 4096
	// maxKeyRequests caps key service requests in progress; more wait in
	// the accept queue. keyRequestTimeout bounds one request, the lookup
	// (database, HSM, deriver) included.
	maxKeyRequests    = 64
	keyRequestTimeout = 5 * time.Second
	maxKeyLine        = 1024
)

var reasonRE = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)

type ticket struct {
	ref      keystore.KeyRef
	identity []byte
	issued   time.Time
}

// ticketTable holds issued tickets until claimed or expired, and the
// tickets of established connections (claimed by admin.sock), so the
// terminator can report how a connection ended (END). key.sock and
// admin.sock are separate sockets, so an END can arrive before the admin
// connection is bound (kept in early, applied at bind) or after it closed
// (closed connections stay known for ticketTTL).
type ticketTable struct {
	mu     sync.Mutex
	m      map[string]ticket
	live   map[string]*ConnInfo
	closed map[string]closedConn
	early  map[string]earlyEnd
}

type closedConn struct {
	ci *ConnInfo
	at time.Time
}

type earlyEnd struct {
	reason string
	at     time.Time
}

var ticketRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

// bind records the connection a claimed ticket belongs to, and applies an
// END that came first.
func (t *ticketTable) bind(id string, ci *ConnInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.live == nil {
		t.live = map[string]*ConnInfo{}
	}
	t.live[id] = ci
	if e, ok := t.early[id]; ok {
		delete(t.early, id)
		ci.setTLSFailure(e.reason)
	}
}

// unbind moves a closed connection's ticket to the closed set.
func (t *ticketTable) unbind(ci *ConnInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ci.ticket == "" || t.live[ci.ticket] != ci {
		return
	}
	delete(t.live, ci.ticket)
	now := time.Now()
	if t.closed == nil {
		t.closed = map[string]closedConn{}
	}
	if len(t.closed) >= maxTickets {
		for k, c := range t.closed {
			if now.Sub(c.at) > ticketTTL {
				delete(t.closed, k)
			}
		}
	}
	if len(t.closed) < maxTickets {
		t.closed[ci.ticket] = closedConn{ci: ci, at: now}
	}
}

// end resolves an END report: the connection of the ticket, live or closed
// recently. An END for a ticket not bound yet is kept for bind (bounded,
// expiring); then nil is returned.
func (t *ticketTable) end(id, reason string) *ConnInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ci := t.live[id]; ci != nil {
		return ci
	}
	if c, ok := t.closed[id]; ok && time.Since(c.at) <= ticketTTL {
		return c.ci
	}
	if !ticketRE.MatchString(id) {
		return nil
	}
	now := time.Now()
	if t.early == nil {
		t.early = map[string]earlyEnd{}
	}
	if len(t.early) >= maxTickets {
		for k, e := range t.early {
			if now.Sub(e.at) > ticketTTL {
				delete(t.early, k)
			}
		}
	}
	if len(t.early) < maxTickets {
		t.early[id] = earlyEnd{reason: reason, at: now}
	}
	return nil
}

func (t *ticketTable) issue(ref keystore.KeyRef, identity []byte) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(b[:])
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]ticket{}
	}
	if len(t.m) >= maxTickets {
		for k, v := range t.m {
			if now.Sub(v.issued) > ticketTTL {
				delete(t.m, k)
			}
		}
		if len(t.m) >= maxTickets {
			return "", errors.New("too many pending handshakes")
		}
	}
	t.m[id] = ticket{ref: ref, identity: append([]byte(nil), identity...), issued: now}
	return id, nil
}

// claim returns and removes a live ticket.
func (t *ticketTable) claim(id string) (ticket, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	tk, ok := t.m[id]
	if !ok {
		return ticket{}, false
	}
	delete(t.m, id)
	if time.Since(tk.issued) > ticketTTL {
		return ticket{}, false
	}
	return tk, true
}

// KeyService answers the terminator's PSK lookups.
type KeyService struct {
	psk     keystore.PSKProvider
	tickets *ticketTable
	uid     int
	logger  *zap.Logger
	// onHandshakeFailure is called for a failed handshake with a known key.
	onHandshakeFailure func(ref keystore.KeyRef, reason string)
	// onConnFailure is called when an established connection ended with a
	// fatal TLS error.
	onConnFailure func(ci *ConnInfo, reason string)
}

// Serve accepts connections on ln until ctx ends.
func (k *KeyService) Serve(ctx context.Context, ln net.Listener) error {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	sem := make(chan struct{}, maxKeyRequests)
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				<-sem
				continue
			}
			return err
		}
		go func() {
			defer func() { <-sem }()
			k.handle(ctx, c)
		}()
	}
}

func (k *KeyService) handle(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	if err := acceptPeer(c, k.uid); err != nil {
		k.logger.Warn("scp81 key service: refused connection", zap.Error(err))
		return
	}
	ctx, cancel := context.WithTimeout(ctx, keyRequestTimeout)
	defer cancel()
	_ = c.SetDeadline(time.Now().Add(keyRequestTimeout))
	// ReadSlice is bounded by the buffer: a longer line fails at once
	// (bufio.ErrBufferFull) instead of growing.
	raw, err := bufio.NewReaderSize(c, maxKeyLine).ReadSlice('\n')
	if err != nil {
		return
	}
	verb, arg, _ := strings.Cut(strings.TrimRight(string(raw), "\r\n"), " ")
	switch verb {
	case "PSK":
		k.lookup(ctx, arg, c)
	case "FAIL":
		tid, reason, _ := strings.Cut(arg, " ")
		if !reasonRE.MatchString(reason) {
			reason = "unspecified"
		}
		if tk, ok := k.tickets.claim(tid); ok {
			k.logger.Info("scp81: TLS handshake failed",
				zap.String("key", tk.ref.String()), zap.String("identity", printableIdentity(tk.identity)), zap.String("reason", reason))
			if k.onHandshakeFailure != nil {
				k.onHandshakeFailure(tk.ref, reason)
			}
		}
		_, _ = c.Write([]byte("OK\n"))
	case "END":
		tid, reason, _ := strings.Cut(arg, " ")
		if !reasonRE.MatchString(reason) {
			reason = "unspecified"
		}
		if ci := k.tickets.end(tid, reason); ci != nil {
			k.logger.Info("scp81: TLS connection failed", zap.String("key", ci.Ref.String()), zap.Uint64("conn", ci.ID), zap.String("reason", reason))
			if k.onConnFailure != nil {
				k.onConnFailure(ci, reason)
			}
		}
		_, _ = c.Write([]byte("OK\n"))
	default:
		_, _ = c.Write([]byte("NO\n"))
	}
}

func (k *KeyService) lookup(ctx context.Context, identityHex string, w io.Writer) {
	no := func() { _, _ = w.Write([]byte("NO\n")) }
	identity, err := hex.DecodeString(identityHex)
	if err != nil || len(identity) == 0 || len(identity) > maxIdentityLen {
		k.logger.Info("scp81: malformed PSK identity request")
		no()
		return
	}
	key, format := scp81.LookupKey(identity)
	m, err := k.psk.ResolvePSK(ctx, key, identity)
	if err != nil {
		if !errors.Is(err, keystore.ErrUnknownIdentity) {
			k.logger.Warn("scp81: PSK lookup failed", zap.Error(err))
		}
		k.logger.Info("scp81: unknown PSK identity", zap.String("identity", printableIdentity(identity)), zap.String("format", format))
		no()
		return
	}
	defer clear(m.PSK)
	tid, err := k.tickets.issue(m.Ref, identity)
	if err != nil {
		k.logger.Warn("scp81: cannot issue ticket", zap.Error(err))
		no()
		return
	}
	k.logger.Info("scp81: PSK identity resolved", zap.String("key", m.Ref.String()), zap.String("format", format))
	// The reply holds the key: one buffer, written and wiped (never a string).
	buf := make([]byte, 0, 4+len(tid)+1+2*len(m.PSK)+1)
	buf = append(buf, "OK "...)
	buf = append(buf, tid...)
	buf = append(buf, ' ')
	buf = hex.AppendEncode(buf, m.PSK)
	buf = append(buf, '\n')
	_, _ = w.Write(buf)
	clear(buf)
}

// printableIdentity renders an identity for logs: as text when printable
// ASCII, else hex; at most 64 bytes.
func printableIdentity(b []byte) string {
	if len(b) > 64 {
		b = b[:64]
	}
	for _, c := range b {
		if c < 0x20 || c > 0x7E {
			return "hex:" + hex.EncodeToString(b)
		}
	}
	return fmt.Sprintf("%q", b)
}
