// Package scp81 is the Remote Administration Server of GlobalPlatform
// Amendment B (RAM/RFM over HTTP over TLS-PSK): the PSK key service and the
// admin HTTP server behind the scp81-tlsd TLS terminator, and the session
// manager that ties admin sessions to campaign cards.
//
//	card --TLS-PSK--> scp81-tlsd --unix:admin.sock--> admin server (this package)
//	                      |
//	                      +----unix:key.sock--------> key service (this package)
//
// See docs/scp81.md.
package scp81

import (
	"encoding/hex"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Endpoint is where a trigger tells the card to connect: OPEN CHANNEL other
// address and port (tag '84') and the HTTP Host (tag '8A'). It is
// independent of the terminator's listen address (NAT, VPN, relays).
type Endpoint struct {
	IP   netip.Addr // IPv4 or IPv6; a host name needs the Amendment B v1.2 DNS tags (not implemented)
	Port uint16
	Host string
}

// Config configures the SCP81 server side.
type Config struct {
	// SocketDir holds key.sock and admin.sock; created 0700, sockets 0600
	// (with SocketGID: 0750 and 0660, group SocketGID).
	SocketDir string
	// SidecarUID is the uid the TLS terminator runs as; connections from
	// another uid are refused (SO_PEERCRED). -1: the engine's own uid.
	SidecarUID int
	// SocketGID is the group of the socket directory and sockets when the
	// terminator runs under another uid: a group shared by the engine and
	// the terminator only (not 0). 0: none (same uid).
	SocketGID int
	// AdminPath is the URI of the first POST (trigger tag '8C').
	AdminPath string
	// Endpoint is the deployment default for the trigger's '84'/'8A'; card
	// and card group settings override it.
	Endpoint Endpoint
	// OPEN CHANNEL parameters of the trigger.
	BearerType   byte
	BearerParams []byte
	BufferSize   uint16
	APN          string
	// Retry policy (tag '86'); RetryCounter 0 omits it.
	RetryCounter uint16
	RetryDelay   time.Duration
	// SessionTimeout bounds one admin session from the card's first POST.
	SessionTimeout time.Duration
	// ResumeWindow is how long an interrupted session waits for the card to
	// come back with X-Admin-Resume (Amendment B 3.5).
	ResumeWindow time.Duration
	// MaxSessions is how many cards at a time may have a session or be expected
	// to connect now. The others wait, their trigger unsent.
	MaxSessions int
	// MaxWaiting is how many cards at a time may have been sent a trigger and
	// not connected. All of them could connect at once.
	MaxWaiting int
	// AnswerTimeout is how long the executor waits for the receipt of a trigger
	// whose SMS is on its way. A card without a connection after that time has
	// its phone off, or is given up.
	AnswerTimeout time.Duration
	// RFMAID is the default RFM application AID for the scp81_rfm_*
	// templates (X-Admin-Targeted-Application).
	RFMAID []byte
	// SendAgentID puts the SGP.02 Agent ID ('8B') in triggers for SGP.02
	// cards.
	SendAgentID bool
}

// ConfigFromEnv reads SCP81_* variables. It returns nil when SCP81 is off
// (SCP81_SOCKET_DIR unset).
func ConfigFromEnv() (*Config, error) {
	dir := os.Getenv("SCP81_SOCKET_DIR")
	if dir == "" {
		return nil, nil
	}
	c := &Config{
		SocketDir:      dir,
		SidecarUID:     -1,
		AdminPath:      envOr("SCP81_ADMIN_PATH", "/scp81/admin"),
		BearerType:     0x03,
		BufferSize:     1400,
		APN:            os.Getenv("SCP81_APN"),
		SessionTimeout: 5 * time.Minute,
		ResumeWindow:   time.Minute,
		MaxSessions:    256,
		AnswerTimeout:  2 * time.Minute,
	}
	switch os.Getenv("SCP81_AGENT_ID") {
	case "", "on":
		c.SendAgentID = true
	case "off":
	default:
		return nil, fmt.Errorf("SCP81_AGENT_ID must be on or off")
	}
	var err error
	if v := os.Getenv("SCP81_SIDECAR_UID"); v != "" {
		if c.SidecarUID, err = strconv.Atoi(v); err != nil {
			return nil, fmt.Errorf("SCP81_SIDECAR_UID: %w", err)
		}
	}
	if v := os.Getenv("SCP81_SOCKET_GID"); v != "" {
		if c.SocketGID, err = strconv.Atoi(v); err != nil || c.SocketGID <= 0 {
			return nil, fmt.Errorf("SCP81_SOCKET_GID must be a group id")
		}
	}
	if c.SidecarUID >= 0 && c.SidecarUID != os.Getuid() && c.SocketGID == 0 {
		// 0700/0600 sockets owned by the engine would refuse the terminator
		// before SO_PEERCRED is even checked.
		return nil, fmt.Errorf("SCP81_SIDECAR_UID %d is not the engine's uid: set SCP81_SOCKET_GID to a group both share", c.SidecarUID)
	}
	if !strings.HasPrefix(c.AdminPath, "/") {
		return nil, fmt.Errorf("SCP81_ADMIN_PATH must start with /")
	}
	if v := os.Getenv("SCP81_CONNECT"); v != "" {
		ap, err := netip.ParseAddrPort(v)
		if err != nil {
			return nil, fmt.Errorf("SCP81_CONNECT must be ip:port (a host name needs the Amendment B v1.2 DNS tags): %w", err)
		}
		c.Endpoint.IP, c.Endpoint.Port = ap.Addr().Unmap(), ap.Port()
	}
	c.Endpoint.Host = os.Getenv("SCP81_HTTP_HOST")
	if v := os.Getenv("SCP81_BEARER"); v != "" {
		b, err := hex.DecodeString(v)
		if err != nil || len(b) == 0 {
			return nil, fmt.Errorf("SCP81_BEARER: bearer type then parameters, hex")
		}
		c.BearerType, c.BearerParams = b[0], b[1:]
	}
	if v := os.Getenv("SCP81_BUFFER_SIZE"); v != "" {
		n, err := strconv.ParseUint(v, 10, 16)
		if err != nil {
			return nil, fmt.Errorf("SCP81_BUFFER_SIZE: %w", err)
		}
		c.BufferSize = uint16(n)
	}
	if v := os.Getenv("SCP81_RETRY"); v != "" { // "<counter>/<delay seconds>"
		cnt, delay, ok := strings.Cut(v, "/")
		n, err1 := strconv.ParseUint(cnt, 10, 16)
		d, err2 := strconv.Atoi(delay)
		if !ok || err1 != nil || err2 != nil || d < 0 || d > 99*3600 {
			return nil, fmt.Errorf("SCP81_RETRY must be <counter>/<seconds>")
		}
		c.RetryCounter, c.RetryDelay = uint16(n), time.Duration(d)*time.Second
	}
	for name, dst := range map[string]*time.Duration{"SCP81_SESSION_TIMEOUT_SEC": &c.SessionTimeout, "SCP81_RESUME_WINDOW_SEC": &c.ResumeWindow} {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("%s must be a positive number of seconds", name)
			}
			*dst = time.Duration(n) * time.Second
		}
	}
	if v := os.Getenv("SCP81_MAX_SESSIONS"); v != "" {
		if c.MaxSessions, err = strconv.Atoi(v); err != nil || c.MaxSessions <= 0 {
			return nil, fmt.Errorf("SCP81_MAX_SESSIONS must be positive")
		}
	}
	c.MaxWaiting = 20 * c.MaxSessions
	if v := os.Getenv("SCP81_MAX_WAITING"); v != "" {
		if c.MaxWaiting, err = strconv.Atoi(v); err != nil || c.MaxWaiting < c.MaxSessions {
			return nil, fmt.Errorf("SCP81_MAX_WAITING must be at least SCP81_MAX_SESSIONS (%d)", c.MaxSessions)
		}
	}
	if v := os.Getenv("SCP81_RFM_AID"); v != "" {
		if c.RFMAID, err = hex.DecodeString(v); err != nil || len(c.RFMAID) < 5 || len(c.RFMAID) > 16 {
			return nil, fmt.Errorf("SCP81_RFM_AID: 5 to 16 bytes, hex")
		}
	}
	return c, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
