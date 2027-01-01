package scp81

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/cluster"
	"ota-platform/internal/keystore"
)

// Several engines: each has a terminator of its own and a card can connect to
// any of them. Its session is in the memory of the engine that has the card.
// TLS ends where the card connected; the plain connection behind it goes
// through a tunnel to that engine, which serves it like one of its own.

const (
	callTunnel = "scp81"
	callEnd    = "scp81-end"
)

// passedConn describes a connection to the engine that has the card.
type passedConn struct {
	Ticket   string          `json:"ticket"`
	Ref      keystore.KeyRef `json:"ref"`
	Identity []byte          `json:"identity"`
	Cipher   string          `json:"cipher"`
	Version  string          `json:"version"`
	Peer     string          `json:"peer"`
	MFL      int             `json:"mfl"`
}

type passedEnd struct {
	Ticket string `json:"ticket"`
	Reason string `json:"reason"`
}

// SetPeers connects the manager with the other engines. Call it before Run.
func (m *Manager) SetPeers(p *cluster.Peers) {
	m.peers = p
	p.HandleTunnel(callTunnel, func(in []byte) (func(net.Conn, *bufio.Reader), error) {
		var pc passedConn
		if err := json.Unmarshal(in, &pc); err != nil {
			return nil, err
		}
		al := m.admin.Load()
		if al == nil {
			return nil, errors.New("the SCP81 admin server does not run here")
		}
		if !p.Mine(pc.Ref.CardID) {
			return nil, errors.New("the card belongs to another engine")
		}
		return func(c net.Conn, r *bufio.Reader) {
			al.take(&infoConn{Conn: c, r: r, info: &ConnInfo{Ref: pc.Ref, Identity: pc.Identity, Cipher: pc.Cipher,
				Version: pc.Version, Peer: pc.Peer, MFL: pc.MFL, ticket: pc.Ticket}})
		}, nil
	})
	p.Handle(callEnd, func(_ context.Context, in []byte) (any, error) {
		var e passedEnd
		if err := json.Unmarshal(in, &e); err != nil {
			return nil, err
		}
		if ci := m.tickets.end(e.Ticket, e.Reason); ci != nil {
			m.connTLSFailed(ci, e.Reason)
		}
		return nil, nil
	})
}

// passOn joins the connection with the engine that has its card, until one side
// ends it. It returns false if that is this engine, or nobody: then there is no
// session either, and the card is told so.
func (m *Manager) passOn(c *infoConn) bool {
	if m.peers == nil {
		return false
	}
	e := m.peers.Elsewhere(c.info.Ref.CardID)
	if e == nil {
		return false
	}
	ci := c.info
	ci.owner = e.URL
	m.tickets.bind(ci.ticket, ci)
	defer m.tickets.unbind(ci)
	defer func() { _ = c.Close() }()
	if reason := ci.tlsFailure(); reason != "" {
		return true // it ended before it began
	}
	up, err := m.peers.Tunnel(context.Background(), e.URL, callTunnel, passedConn{Ticket: ci.ticket, Ref: ci.Ref,
		Identity: ci.Identity, Cipher: ci.Cipher, Version: ci.Version, Peer: ci.Peer, MFL: ci.MFL})
	if err != nil {
		// The card tries again, as after any lost connection.
		m.logger.Warn("scp81: the engine that has the card does not take its connection",
			zap.String("engine", e.Name), zap.String("card_id", ci.Ref.CardID), zap.Error(err))
		return true
	}
	done := make(chan struct{}, 2)
	join := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go join(up, c)
	go join(c, up)
	<-done
	_ = up.Close()
	return true
}

// passOnEnd tells the engine that has the card how its connection ended. The
// terminator keeps the connection open meanwhile, so for the owner this comes
// before the end of the tunnel, or it cannot be reached.
func (m *Manager) passOnEnd(ci *ConnInfo, reason string) {
	var err error
	for range 4 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = m.peers.Call(ctx, ci.owner, callEnd, passedEnd{Ticket: ci.ticket, Reason: reason}, nil)
		cancel()
		if err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	m.logger.Error("scp81: the engine that has the card does not know that its TLS connection failed", zap.String("card_id", ci.Ref.CardID), zap.Error(err))
}

// Busy returns the card groups with a session under way. Sessions exist only
// here, so the groups stay until those have ended. A card that has not connected
// can move: the next engine finds its trigger (recall).
func (m *Manager) Busy() map[int16]bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[int16]bool{}
	add := func(cardID string) {
		if id, err := uuid.Parse(cardID); err == nil {
			out[cardgroup.Of(id)] = true
		}
	}
	for id := range m.sessions {
		add(id)
	}
	for id := range m.ending {
		add(id)
	}
	return out
}
