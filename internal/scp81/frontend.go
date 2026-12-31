package scp81

import (
	"bufio"
	"context"
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/keystore"
)

// Admin socket header, sent by the terminator once the TLS handshake is
// done and before the plaintext HTTP of the connection:
//
//	SCP81/1 <ticket> <cipher> <protocol version> <peer address> <max fragment length>\r\n
//
// The admin server trusts it because only the terminator's uid can connect
// to admin.sock, and it binds the connection to a key only through the
// ticket the key service issued for that handshake.

const headerMagic = "SCP81/1"

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9._:\[\]-]{1,80}$`)

// ConnInfo describes one TLS connection of a card.
type ConnInfo struct {
	ID       uint64
	Ref      keystore.KeyRef // key the card authenticated with
	Identity []byte
	Cipher   string
	Version  string
	Peer     string
	MFL      int // negotiated max fragment length, 0 = none

	ticket  string                 // the key service ticket of its handshake
	failure atomic.Pointer[string] // set when the terminator reported a fatal TLS error
	owner   string                 // the engine that has the card and gets the connection; "": this one
}

func (ci *ConnInfo) setTLSFailure(reason string) { ci.failure.CompareAndSwap(nil, &reason) }

// tlsFailure is the reason of a fatal TLS error on the connection, or "".
func (ci *ConnInfo) tlsFailure() string {
	if r := ci.failure.Load(); r != nil {
		return *r
	}
	return ""
}

type connInfoKey struct{}

func connInfoFrom(ctx context.Context) *ConnInfo {
	ci, _ := ctx.Value(connInfoKey{}).(*ConnInfo)
	return ci
}

// infoConn is an admin socket connection after its header.
type infoConn struct {
	net.Conn
	r    *bufio.Reader
	info *ConnInfo
}

func (c *infoConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// parseHeader parses the admin socket header line (without CRLF).
func parseHeader(line string) (ticketID string, ci *ConnInfo, err error) {
	f := strings.Split(line, " ")
	if len(f) != 6 || f[0] != headerMagic {
		return "", nil, errors.New("bad header")
	}
	for _, t := range f[1:] {
		if !tokenRE.MatchString(t) {
			return "", nil, errors.New("bad header token")
		}
	}
	mfl, err := strconv.Atoi(f[5])
	if err != nil || mfl < 0 || mfl > 16384 {
		return "", nil, errors.New("bad max fragment length")
	}
	return f[1], &ConnInfo{Cipher: f[2], Version: f[3], Peer: f[4], MFL: mfl}, nil
}

// adminListener turns admin.sock connections into HTTP connections with
// ConnInfo. Headers are read off the accept loop with a deadline, so a slow
// peer cannot stall other connections.
type adminListener struct {
	ln      net.Listener
	tickets *ticketTable
	uid     int
	logger  *zap.Logger
	ready   chan net.Conn
	done    chan struct{}
	once    sync.Once
	nextID  atomic.Uint64
	// passOn hands the connection to the engine that has its card. False: it
	// is this one.
	passOn func(*infoConn) bool
}

func newAdminListener(ln net.Listener, tickets *ticketTable, uid int, passOn func(*infoConn) bool, logger *zap.Logger) *adminListener {
	l := &adminListener{passOn: passOn, ln: ln, tickets: tickets, uid: uid, logger: logger, ready: make(chan net.Conn), done: make(chan struct{})}
	go l.acceptLoop()
	return l
}

func (l *adminListener) acceptLoop() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			select {
			case <-l.done:
				return
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				_ = l.Close()
				return
			}
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go l.prepare(c)
	}
}

func (l *adminListener) prepare(c net.Conn) {
	if err := acceptPeer(c, l.uid); err != nil {
		l.logger.Warn("scp81 admin socket: refused connection", zap.Error(err))
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReaderSize(c, 4096)
	line, err := br.ReadSlice('\n')
	if err != nil || len(line) > 512 {
		_ = c.Close()
		return
	}
	tid, ci, err := parseHeader(strings.TrimRight(string(line), "\r\n"))
	if err != nil {
		l.logger.Warn("scp81 admin socket: bad header", zap.Error(err))
		_ = c.Close()
		return
	}
	tk, ok := l.tickets.claim(tid)
	if !ok {
		l.logger.Warn("scp81 admin socket: unknown or used ticket")
		_ = c.Close()
		return
	}
	_ = c.SetReadDeadline(time.Time{})
	ci.Ref, ci.Identity, ci.ticket = tk.ref, tk.identity, tid
	if ic := (&infoConn{Conn: c, r: br, info: ci}); !l.passOn(ic) {
		l.take(ic)
	}
}

// take gives the connection to the HTTP server.
func (l *adminListener) take(c *infoConn) {
	c.info.ID = l.nextID.Add(1)
	l.tickets.bind(c.info.ticket, c.info)
	select {
	case l.ready <- c:
	case <-l.done:
		l.tickets.unbind(c.info)
		_ = c.Close()
	}
}

func (l *adminListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *adminListener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.done)
		err = l.ln.Close()
	})
	return err
}

func (l *adminListener) Addr() net.Addr { return l.ln.Addr() }
