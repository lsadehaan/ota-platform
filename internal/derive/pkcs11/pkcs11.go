//go:build pkcs11

// Package pkcs11 keeps the master keys of key derivation in an HSM behind a
// PKCS#11 library (docs/key-derivation.md). It needs cgo, so an engine has it
// only when built with the tag pkcs11.
//
// Environment:
//
//	OTA_PKCS11_MODULE    path of the vendor's library
//	OTA_PKCS11_TOKEN     label of the token
//	OTA_PKCS11_PIN_FILE  file with the user PIN
//	OTA_PKCS11_SESSIONS  sessions used at the same time (default 16)
package pkcs11

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	p11 "github.com/miekg/pkcs11"
	"go.uber.org/zap"

	"ota-platform/internal/derive"
)

// Name is the provider's name.
const Name = "pkcs11"

func init() { derive.RegisterProvider(Name, FromEnv) }

// recheck is how long an object handle is used before the key is looked up
// again: somebody may have replaced the key under its name.
const recheck = time.Minute

// Provider is a logged-in token.
type Provider struct {
	lib    *p11.Ctx
	token  string
	logger *zap.Logger
	slots  chan struct{} // one token per call under way
	dial   chan struct{} // held while connecting: a lock one can stop waiting for

	done chan struct{} // closed by Close

	idleNow chan struct{} // a hint that active fell to 0

	// mu protects what follows. It is never held during a call to the library,
	// which may hang.
	mu      sync.Mutex
	closed  bool
	up      bool
	keysGen int // grows when a handle turns out to be stale
	active  int // sessions in use. Connecting again waits for them
	slot    uint
	pin     string
	locked  error // the PIN was refused: no further attempt, the token would lock
	idle    []*session
}

// session is a session of the token with the keys found in it. A handle is
// used only in the session it was found in: some libraries want that.
type session struct {
	h    p11.SessionHandle
	gen  int // keysGen when keys was empty
	keys map[string]object
}

type object struct {
	h  p11.ObjectHandle
	at time.Time
}

// FromEnv connects to the token the environment names.
func FromEnv(logger *zap.Logger) (derive.Provider, error) {
	module, token, pinFile := os.Getenv("OTA_PKCS11_MODULE"), os.Getenv("OTA_PKCS11_TOKEN"), os.Getenv("OTA_PKCS11_PIN_FILE")
	if module == "" || token == "" || pinFile == "" {
		return nil, errors.New("pkcs11: set OTA_PKCS11_MODULE, OTA_PKCS11_TOKEN and OTA_PKCS11_PIN_FILE")
	}
	pin, err := os.ReadFile(pinFile) //nolint:gosec // path from the operator
	if err != nil {
		return nil, fmt.Errorf("pkcs11: PIN file: %w", err)
	}
	sessions := 16
	if v := os.Getenv("OTA_PKCS11_SESSIONS"); v != "" {
		if sessions, err = strconv.Atoi(v); err != nil || sessions < 1 || sessions > 1024 {
			return nil, errors.New("pkcs11: OTA_PKCS11_SESSIONS must be 1 to 1024")
		}
	}
	return New(module, token, strings.TrimRight(string(pin), "\r\n"), sessions, logger)
}

// startWait is how long the engine waits for the library when it starts.
const startWait = 20 * time.Second

// New loads the library and logs in to the token.
func New(module, token, pin string, sessions int, logger *zap.Logger) (*Provider, error) {
	type result struct {
		p   *Provider
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := open(module, token, pin, sessions, logger)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		return r.p, r.err
	case <-time.After(startWait):
		// The library stays loaded: it is still at work.
		return nil, fmt.Errorf("pkcs11: %s did not connect within %v", module, startWait)
	}
}

func open(module, token, pin string, sessions int, logger *zap.Logger) (*Provider, error) {
	lib := p11.New(module)
	if lib == nil {
		return nil, fmt.Errorf("pkcs11: cannot load %s", module)
	}
	if err := lib.Initialize(); err != nil {
		lib.Destroy()
		return nil, fmt.Errorf("pkcs11: initialize: %w", err)
	}
	p := &Provider{lib: lib, token: token, pin: pin, logger: logger, slots: make(chan struct{}, sessions), dial: make(chan struct{}, 1), done: make(chan struct{}), idleNow: make(chan struct{}, 1)}
	if err := p.connect(); err != nil {
		_ = p.Close()
		return nil, err
	}
	return p, nil
}

// Name implements derive.Provider.
func (p *Provider) Name() string { return Name }

var errClosed = errors.New("pkcs11: closed")

// closeWait is how long Close waits for calls under way.
const closeWait = 5 * time.Second

// Close unloads the library once no call is under way. With a call that hangs
// it leaves the library to the end of the process: unloading it then could
// crash the engine.
func (p *Provider) Close() error {
	p.mu.Lock()
	was := p.closed
	p.closed, p.up = true, false
	p.mu.Unlock()
	if was {
		return nil
	}
	close(p.done)
	timeout := time.After(closeWait)
	for range cap(p.slots) {
		select {
		case p.slots <- struct{}{}: // never given back
		case <-timeout:
			return errors.New("pkcs11: a call to the library does not end; the library stays loaded")
		}
	}
	end := make(chan error, 1)
	go func() {
		err := p.lib.Finalize()
		p.lib.Destroy()
		end <- err
	}()
	select {
	case err := <-end:
		return err
	case <-timeout:
		return errors.New("pkcs11: the library does not finish")
	}
}

// connect finds the token, opens a session and logs in. The caller holds
// dial, up is false and no session is in use.
func (p *Provider) connect() error {
	p.mu.Lock()
	locked, pin := p.locked, p.pin
	p.mu.Unlock()
	if locked != nil {
		return locked
	}
	slots, err := p.lib.GetSlotList(true)
	if err != nil {
		return fmt.Errorf("pkcs11: slots: %w", err)
	}
	slot, n := uint(0), 0
	for _, s := range slots {
		info, err := p.lib.GetTokenInfo(s)
		if err != nil {
			continue
		}
		if strings.TrimRight(info.Label, " \x00") == p.token {
			slot = s
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("pkcs11: %d tokens are named %q, want 1", n, p.token)
	}
	// What is left of a lost connection.
	_ = p.lib.CloseAllSessions(slot)
	// The login holds as long as one session is open.
	anchor, err := p.lib.OpenSession(slot, p11.CKF_SERIAL_SESSION)
	if err != nil {
		return fmt.Errorf("pkcs11: open session: %w", err)
	}
	if err := p.lib.Login(anchor, p11.CKU_USER, pin); err != nil && !is(err, p11.CKR_USER_ALREADY_LOGGED_IN) {
		err = fmt.Errorf("pkcs11: login: %w", err)
		if is(err, p11.CKR_PIN_INCORRECT, p11.CKR_PIN_LOCKED, p11.CKR_PIN_INVALID, p11.CKR_PIN_LEN_RANGE, p11.CKR_PIN_EXPIRED) {
			err = fmt.Errorf("%w; not tried again until the engine is restarted", err)
			p.mu.Lock()
			p.locked = err
			p.mu.Unlock()
		}
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.slot, p.idle = slot, nil
	p.up = !p.closed
	return nil
}

// ready connects again if the connection is lost. Closing sessions that other
// calls still use could crash the library, so it waits for them to end.
func (p *Provider) ready(ctx context.Context) error {
	state := func() (up bool, active int, err error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.closed {
			err = errClosed
		}
		return p.up, p.active, err
	}
	if up, _, err := state(); up || err != nil {
		return err
	}
	select {
	case p.dial <- struct{}{}:
		defer func() { <-p.dial }()
	case <-p.done:
		return errClosed
	case <-ctx.Done():
		return fmt.Errorf("pkcs11: waiting for the connection: %w", ctx.Err())
	}
	for {
		up, active, err := state()
		if up || err != nil {
			return err // another call has connected
		}
		if active == 0 {
			break
		}
		select {
		case <-p.idleNow:
		case <-p.done:
			return errClosed
		case <-ctx.Done():
			return fmt.Errorf("pkcs11: the connection is lost, and a call on it does not end: %w", ctx.Err())
		}
	}
	if err := p.connect(); err != nil {
		return err
	}
	p.logger.Info("pkcs11: connected again", zap.String("token", p.token))
	return nil
}

func is(err error, codes ...uint) bool {
	var e p11.Error
	if !errors.As(err, &e) {
		return false
	}
	for _, c := range codes {
		if uint(e) == c {
			return true
		}
	}
	return false
}

// lost tells that the connection is gone, and not only this operation failed.
func lost(err error) bool {
	return is(err, p11.CKR_SESSION_HANDLE_INVALID, p11.CKR_SESSION_CLOSED, p11.CKR_USER_NOT_LOGGED_IN, p11.CKR_DEVICE_ERROR,
		p11.CKR_DEVICE_REMOVED, p11.CKR_TOKEN_NOT_PRESENT, p11.CKR_GENERAL_ERROR)
}

// with runs f in a session of its own.
func (p *Provider) with(ctx context.Context, f func(*session) error) error {
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	case <-p.done:
		return errClosed
	case <-ctx.Done():
		return fmt.Errorf("pkcs11: waiting for a session: %w", ctx.Err())
	}
	if err := p.ready(ctx); err != nil {
		return err
	}
	p.mu.Lock()
	if !p.up { // lost again at once
		p.mu.Unlock()
		return fmt.Errorf("pkcs11: %w", derive.ErrRetry)
	}
	p.active++
	slot, gen := p.slot, p.keysGen
	var s *session
	if n := len(p.idle); n > 0 {
		s, p.idle = p.idle[n-1], p.idle[:n-1]
	}
	p.mu.Unlock()
	keep := false
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if keep && p.up {
			p.idle = append(p.idle, s)
		}
		if p.active--; p.active == 0 {
			select {
			case p.idleNow <- struct{}{}:
			default:
			}
		}
	}()
	if s == nil {
		h, err := p.lib.OpenSession(slot, p11.CKF_SERIAL_SESSION)
		if err != nil {
			return p.failed(err)
		}
		s = &session{h: h, gen: gen, keys: map[string]object{}}
	}
	if s.gen != gen {
		clear(s.keys)
		s.gen = gen
	}
	if err := f(s); err != nil {
		// An operation may still be active in it.
		_ = p.lib.CloseSession(s.h)
		return p.failed(err)
	}
	keep = true
	return nil
}

func (p *Provider) failed(err error) error {
	switch {
	case lost(err):
		p.mu.Lock()
		if p.up {
			p.up = false
			p.logger.Warn("pkcs11: connection lost", zap.String("token", p.token), zap.Error(err))
		}
		p.mu.Unlock()
	case is(err, p11.CKR_KEY_HANDLE_INVALID, p11.CKR_OBJECT_HANDLE_INVALID):
		// The key was replaced: the other sessions look it up again too.
		p.mu.Lock()
		p.keysGen++
		p.mu.Unlock()
	default:
		return fmt.Errorf("pkcs11: %w", err)
	}
	return fmt.Errorf("pkcs11: %w: %w", derive.ErrRetry, err)
}

// Open implements derive.Provider. The key is looked up with its first use.
func (p *Provider) Open(_ context.Context, ref derive.KeyRef) (derive.MasterKey, error) {
	return &key{p: p, ref: ref}, nil
}

// object returns the key's handle in session s, looked up and checked.
func (p *Provider) object(ctx context.Context, s *session, ref derive.KeyRef) (p11.ObjectHandle, error) {
	name := ref.ID + "\x00" + ref.Algorithm + "\x00" + ref.Label
	if o, ok := s.keys[name]; ok && time.Since(o.at) < recheck {
		return o.h, nil
	}
	delete(s.keys, name)
	h, err := p.find(s.h, ref.Label, ref.Algorithm)
	if err != nil {
		return 0, err
	}
	if ref.Check != nil {
		if err := ref.Check(ctx, &bound{lib: p.lib, s: s.h, h: h, alg: ref.Algorithm}); err != nil {
			return 0, err
		}
		s.keys[name] = object{h, time.Now()}
	}
	return h, nil
}

// find looks a key up and refuses one the HSM would give out.
func (p *Provider) find(sh p11.SessionHandle, label, alg string) (p11.ObjectHandle, error) {
	if err := p.lib.FindObjectsInit(sh, []*p11.Attribute{
		p11.NewAttribute(p11.CKA_CLASS, p11.CKO_SECRET_KEY), p11.NewAttribute(p11.CKA_LABEL, label), p11.NewAttribute(p11.CKA_TOKEN, true)}); err != nil {
		return 0, err
	}
	objs, _, err := p.lib.FindObjects(sh, 2)
	if err != nil {
		return 0, err
	}
	if err := p.lib.FindObjectsFinal(sh); err != nil {
		return 0, err
	}
	if len(objs) == 0 {
		return 0, fmt.Errorf("the token has no secret key named %q", label)
	}
	if len(objs) > 1 {
		return 0, fmt.Errorf("the token has several secret keys named %q", label)
	}
	as, err := p.lib.GetAttributeValue(sh, objs[0], []*p11.Attribute{
		p11.NewAttribute(p11.CKA_KEY_TYPE, nil), p11.NewAttribute(p11.CKA_SENSITIVE, nil), p11.NewAttribute(p11.CKA_EXTRACTABLE, nil)})
	if err != nil {
		return 0, err
	}
	if len(as) != 3 || len(as[1].Value) != 1 || as[1].Value[0] != 1 || len(as[2].Value) != 1 || as[2].Value[0] != 0 {
		return 0, fmt.Errorf("key %q can be read out of the token: it must be sensitive and not extractable", label)
	}
	if t := number(as[0].Value); !keyTypes[alg][t] {
		return 0, fmt.Errorf("key %q has key type 0x%x, which is not for algorithm %s", label, t, alg)
	}
	if alg != derive.AlgDES {
		as, err := p.lib.GetAttributeValue(sh, objs[0], []*p11.Attribute{p11.NewAttribute(p11.CKA_VALUE_LEN, nil)})
		if err != nil {
			return 0, err
		}
		n := uint(0)
		if len(as) == 1 {
			n = number(as[0].Value)
		}
		if n < 16 || n > 64 {
			return 0, fmt.Errorf("key %q has %d bytes; a master key has 16 to 64", label, n)
		}
	}
	return objs[0], nil
}

// keyTypes: a key of type CKK_SHA384_HMAC is not among them, as its check value
// needs HMAC-SHA-256.
var keyTypes = map[string]map[uint]bool{
	derive.AlgAES:  {p11.CKK_AES: true},
	derive.AlgDES:  {p11.CKK_DES2: true, p11.CKK_DES3: true},
	derive.AlgHMAC: {p11.CKK_GENERIC_SECRET: true, p11.CKK_SHA256_HMAC: true},
}

// number reads a CK_ULONG, little-endian on all platforms the engine runs on.
func number(b []byte) uint {
	var n uint
	for i := len(b) - 1; i >= 0; i-- {
		n = n<<8 | uint(b[i])
	}
	return n
}

// key is a key of the token, used in any session.
type key struct {
	p   *Provider
	ref derive.KeyRef
}

func (k *key) Algorithm() string { return k.ref.Algorithm }
func (k *key) Close()            {}

func (k *key) do(ctx context.Context, f func(*bound) ([]byte, error)) ([]byte, error) {
	var out []byte
	err := k.p.with(ctx, func(s *session) error {
		h, err := k.p.object(ctx, s, k.ref)
		if err != nil {
			return err
		}
		out, err = f(&bound{lib: k.p.lib, s: s.h, h: h, alg: k.ref.Algorithm})
		return err
	})
	if err != nil {
		clear(out)
		return nil, err
	}
	return out, nil
}

// Encrypt implements derive.MasterKey.
func (k *key) Encrypt(ctx context.Context, mode derive.Mode, iv, data []byte) ([]byte, error) {
	return k.do(ctx, func(b *bound) ([]byte, error) { return b.Encrypt(ctx, mode, iv, data) })
}

// CMAC implements derive.MasterKey.
func (k *key) CMAC(ctx context.Context, data []byte) ([]byte, error) {
	return k.do(ctx, func(b *bound) ([]byte, error) { return b.CMAC(ctx, data) })
}

// HMAC implements derive.MasterKey.
func (k *key) HMAC(ctx context.Context, hash string, data []byte) ([]byte, error) {
	return k.do(ctx, func(b *bound) ([]byte, error) { return b.HMAC(ctx, hash, data) })
}

// HKDFExtract implements derive.MasterKey: the master key is the message of
// an HMAC there, which a token does not do with a key it keeps.
func (k *key) HKDFExtract(context.Context, string, []byte) ([]byte, error) {
	return nil, derive.ErrNotSupported
}

// bound is a key in one session.
type bound struct {
	lib *p11.Ctx
	s   p11.SessionHandle
	h   p11.ObjectHandle
	alg string
}

func (b *bound) Algorithm() string { return b.alg }
func (b *bound) Close()            {}

func length(out []byte, err error, want int) ([]byte, error) {
	if err == nil && len(out) != want {
		err = fmt.Errorf("the token returned %d bytes, not %d", len(out), want)
	}
	if err != nil {
		clear(out)
		return nil, err
	}
	return out, nil
}

func (b *bound) sign(mech uint, size int, data []byte) ([]byte, error) {
	if err := b.lib.SignInit(b.s, []*p11.Mechanism{p11.NewMechanism(mech, nil)}, b.h); err != nil {
		return nil, err
	}
	out, err := b.lib.Sign(b.s, data)
	return length(out, err, size)
}

func (b *bound) Encrypt(_ context.Context, mode derive.Mode, iv, data []byte) ([]byte, error) {
	var mech uint
	switch {
	case b.alg == derive.AlgAES && mode == derive.ECB:
		mech = p11.CKM_AES_ECB
	case b.alg == derive.AlgAES && mode == derive.CBC:
		mech = p11.CKM_AES_CBC
	case b.alg == derive.AlgDES && mode == derive.ECB:
		mech = p11.CKM_DES3_ECB
	case b.alg == derive.AlgDES && mode == derive.CBC:
		mech = p11.CKM_DES3_CBC
	default:
		return nil, fmt.Errorf("key algorithm %s does not encrypt", b.alg)
	}
	if err := b.lib.EncryptInit(b.s, []*p11.Mechanism{p11.NewMechanism(mech, iv)}, b.h); err != nil {
		return nil, err
	}
	out, err := b.lib.Encrypt(b.s, data)
	return length(out, err, len(data))
}

func (b *bound) CMAC(_ context.Context, data []byte) ([]byte, error) {
	if b.alg != derive.AlgAES {
		return nil, fmt.Errorf("key algorithm %s has no AES-CMAC", b.alg)
	}
	return b.sign(p11.CKM_AES_CMAC, 16, data)
}

func (b *bound) HMAC(_ context.Context, hash string, data []byte) ([]byte, error) {
	if b.alg != derive.AlgHMAC {
		return nil, fmt.Errorf("key algorithm %s has no HMAC", b.alg)
	}
	switch hash {
	case derive.SHA256:
		return b.sign(p11.CKM_SHA256_HMAC, 32, data)
	case derive.SHA384:
		return b.sign(p11.CKM_SHA384_HMAC, 48, data)
	}
	return nil, fmt.Errorf("no HMAC with %q", hash)
}

func (b *bound) HKDFExtract(context.Context, string, []byte) ([]byte, error) {
	return nil, derive.ErrNotSupported
}
