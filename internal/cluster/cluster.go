// Package cluster carries the calls between the engines that share a database:
// HTTP on an address of its own, every request signed with the key the engines
// share. What the calls are for is decided by those who register them.
package cluster

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"ota-platform/internal/config"
)

const (
	// maxAge is how far the clocks of two engines may differ, delay included.
	maxAge  = 30 * time.Second
	maxBody = 16 << 20
	// callTimeout is for one call. The other engine may have to wait for the
	// database.
	callTimeout = 20 * time.Second
	// tunnelTimeout is how long a tunnel may take to stand.
	tunnelTimeout = 5 * time.Second

	headerTime = "X-OTA-Time"
	headerSign = "X-OTA-Signature"
	minKey     = 32
)

// Config says how other engines reach this one.
type Config struct {
	Addr string // where it listens
	URL  string // where the others call it
	Key  string // the same for all engines
}

// ConfigFromEnv reads OTA_CLUSTER_URL, OTA_CLUSTER_KEY and OTA_CLUSTER_ADDR.
// It returns nil without OTA_CLUSTER_URL: the engine works alone.
func ConfigFromEnv(e *config.Env) *Config {
	c := &Config{Addr: e.String("OTA_CLUSTER_ADDR", ":8081"), URL: strings.TrimRight(e.String("OTA_CLUSTER_URL", ""), "/"), Key: e.String("OTA_CLUSTER_KEY", "")}
	if c.URL == "" {
		if c.Key != "" {
			e.Fail("OTA_CLUSTER_KEY is set, but not OTA_CLUSTER_URL, where the other engines reach this one")
		}
		return nil
	}
	if u, err := url.Parse(c.URL); err != nil || u.Host == "" || u.Path != "" || u.Scheme != "http" && u.Scheme != "https" {
		e.Fail("OTA_CLUSTER_URL=%q: want a URL like http://10.0.0.5:8081", c.URL)
	}
	if len(c.Key) < minKey {
		e.Fail("OTA_CLUSTER_KEY needs at least %d characters, the same on every engine (openssl rand -hex 32)", minKey)
	}
	return c
}

// Node is this engine's end of the calls.
type Node struct {
	cfg    Config
	client *http.Client
	mux    *http.ServeMux
	logger *zap.Logger
}

// New creates the node. Register the calls it answers with Handle.
func New(cfg Config, logger *zap.Logger) *Node {
	n := &Node{cfg: cfg, mux: http.NewServeMux(), logger: logger,
		client: &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 256, IdleConnTimeout: 90 * time.Second}}}
	n.Handle("ping", func(context.Context, []byte) (any, error) { return nil, nil })
	return n
}

// ErrRefused is returned by a handler that cannot do what is asked, and by the
// call then. Asking again, or another engine, can help.
var ErrRefused = errors.New("refused by the other engine")

// errFailed is an answer of the other engine that it failed.
var errFailed = errors.New("failed at the other engine")

// Handle answers calls of name. in is the JSON of the caller; the result goes
// back as JSON.
func (n *Node) Handle(name string, h func(ctx context.Context, in []byte) (any, error)) {
	n.HandleHTTP(name, func(w http.ResponseWriter, r *http.Request, in []byte) {
		out, err := h(r.Context(), in)
		switch {
		case errors.Is(err, ErrRefused):
			http.Error(w, err.Error(), http.StatusConflict)
		case err != nil:
			n.logger.Warn("call of another engine failed", zap.String("call", name), zap.Error(err))
			http.Error(w, err.Error(), http.StatusInternalServerError)
		case out == nil:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		}
	})
}

// HandleHTTP answers calls of name with the raw request, whose body was read.
func (n *Node) HandleHTTP(name string, h func(w http.ResponseWriter, r *http.Request, in []byte)) {
	n.mux.HandleFunc("POST /cluster/"+name, func(w http.ResponseWriter, r *http.Request) {
		in, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
		if err != nil {
			http.Error(w, "body too large or cut off", http.StatusBadRequest)
			return
		}
		if err := n.verify(r, in); err != nil {
			n.logger.Warn("call refused", zap.String("call", name), zap.String("from", r.RemoteAddr), zap.Error(err))
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		h(w, r, in)
	})
}

// HandleTunnel answers calls of name with a connection of its own. h gets it
// after the caller was told that it stands, with a reader for what the caller
// sends, and closes it; an error before is the answer to the caller.
func (n *Node) HandleTunnel(name string, h func(in []byte) (take func(net.Conn, *bufio.Reader), err error)) {
	n.HandleHTTP(name, func(w http.ResponseWriter, _ *http.Request, in []byte) {
		take, err := h(in)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		c, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = c.SetDeadline(time.Time{})
		if _, err := io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+name+"\r\n\r\n"); err != nil {
			_ = c.Close()
			return
		}
		take(c, rw.Reader)
	})
}

// Tunnel calls name on the engine at base and returns the connection to what
// answers there.
func (n *Node) Tunnel(ctx context.Context, base, name string, in any) (io.ReadWriteCloser, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	// The context of a request ends its connection too: only the wait for the
	// answer is bounded.
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(tunnelTimeout, cancel)
	req, err := n.Request(ctx, base, name, body)
	if err != nil {
		cancel()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", name)
	resp, err := n.client.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	c, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok || !timer.Stop() {
		why, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("%s: status %d: %s", name, resp.StatusCode, strings.TrimSpace(string(why)))
	}
	return tunnel{c, cancel}, nil
}

type tunnel struct {
	io.ReadWriteCloser
	cancel context.CancelFunc
}

func (t tunnel) Close() error {
	defer t.cancel()
	return t.ReadWriteCloser.Close()
}

// URL is where the other engines call this one.
func (n *Node) URL() string { return n.cfg.URL }

// Handler serves the calls.
func (n *Node) Handler() http.Handler { return n.mux }

func (n *Node) sign(path, at string, body []byte) string {
	m := hmac.New(sha256.New, []byte(n.cfg.Key))
	_, _ = fmt.Fprintf(m, "%s\n%s\n", path, at)
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func (n *Node) verify(r *http.Request, body []byte) error {
	at := r.Header.Get(headerTime)
	if !hmac.Equal([]byte(n.sign(r.URL.Path, at, body)), []byte(r.Header.Get(headerSign))) {
		return errors.New("wrong signature: OTA_CLUSTER_KEY must be the same on every engine")
	}
	sec, err := strconv.ParseInt(at, 10, 64)
	if err != nil {
		return errors.New("no time")
	}
	if d := time.Since(time.Unix(sec, 0)); d > maxAge || d < -maxAge {
		return fmt.Errorf("signed %s ago: the clocks of the engines differ too much", d.Round(time.Second))
	}
	return nil
}

// Request is a signed call of name to the engine at base.
func (n *Node) Request(ctx context.Context, base, name string, body []byte) (*http.Request, error) {
	path := "/cluster/" + name
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	at := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerTime, at)
	req.Header.Set(headerSign, n.sign(path, at, body))
	return req, nil
}

// Call calls name on the engine at base; out, if not nil, gets the result.
func (n *Node) Call(ctx context.Context, base, name string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := n.Request(ctx, base, name, body)
	if err != nil {
		return err
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	switch {
	case err != nil:
		return fmt.Errorf("%s: %w", name, err)
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrRefused, strings.TrimSpace(string(answer)))
	case resp.StatusCode >= 300:
		return fmt.Errorf("%s: %w: status %d: %s", name, errFailed, resp.StatusCode, strings.TrimSpace(string(answer)))
	case out == nil:
		return nil
	}
	return json.Unmarshal(answer, out)
}
