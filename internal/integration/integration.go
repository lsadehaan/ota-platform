// Package integration is the engine's side of the IDNTEQ product integration
// contract (version 2): the manifest at /.well-known/idnteq.json, the
// console's signed identity header, embedded mode and the path prefix the
// console's proxy serves the engine under. Without the console none of it is
// needed: the engine has its own sign-in, pages and dashboard.
package integration

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

// Contract is the version of the integration contract implemented here.
const Contract = 2

// Paths and headers of the contract.
const (
	ManifestPath   = "/.well-known/idnteq.json"
	WidgetsPath    = "/ui/widgets.js"
	EmbedHeader    = "X-Idnteq-Embed"
	IdentityHeader = "X-Idnteq-Identity"
	PrefixHeader   = "X-Forwarded-Prefix"
)

// InstanceFromEnv is the engine's instance id: OTA_INSTANCE, else
// OTEL_SERVICE_INSTANCE_ID, else "ota-platform". The manifest, the metrics'
// instance label and the identity audience all use it.
func InstanceFromEnv() string {
	for _, k := range []string{"OTA_INSTANCE", "OTEL_SERVICE_INSTANCE_ID"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return "ota-platform"
}

// Issuer is the iss claim of the console's identity tokens.
const Issuer = "idnteq-console"

// clockSkew allowed between the console and the engine.
const clockSkew = 30 * time.Second

// Identity is the console user a request is made for.
type Identity struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Subject  string `json:"sub"`
	Role     string `json:"role"`
	// ProductRole is the user's engine role when the console gives one
	// (contract 2); it replaces Role.
	ProductRole string `json:"product_role,omitempty"`
	IssuedAt    int64  `json:"iat"`
	Expires     int64  `json:"exp"`
}

// EngineRole is the role the engine applies: the product role when the
// console sends one, else the console role.
func (id *Identity) EngineRole() string {
	if id.ProductRole != "" {
		return id.ProductRole
	}
	return id.Role
}

// consoleRoles are the roles the console forwards; they are also engine roles.
var consoleRoles = map[string]bool{"viewer": true, "operator": true, "admin": true}

// productRoles are the engine roles a console user can be given as product_role.
var productRoles = map[string]bool{"viewer": true, "operator": true, "key_custodian": true, "admin": true}

// IdentityVerifier checks X-Idnteq-Identity. The zero value (no secret)
// ignores the header.
type IdentityVerifier struct {
	secret   []byte
	instance string
	now      func() time.Time
}

// NewIdentityVerifier trusts tokens signed with secret (at least 32 bytes)
// for the instance id. An empty secret turns the header off.
func NewIdentityVerifier(secret []byte, instance string) (*IdentityVerifier, error) {
	if len(secret) == 0 {
		return &IdentityVerifier{}, nil
	}
	if len(secret) < 32 {
		return nil, errors.New("the identity secret must be at least 32 bytes")
	}
	if instance == "" {
		return nil, errors.New("the identity header needs the instance id")
	}
	return &IdentityVerifier{secret: secret, instance: instance, now: time.Now}, nil
}

// Enabled reports whether the header is trusted.
func (v *IdentityVerifier) Enabled() bool { return v != nil && len(v.secret) > 0 }

// From returns the console user of the request, or nil when the header is
// absent, not trusted or not valid.
func (v *IdentityVerifier) From(r *http.Request) *Identity {
	if !v.Enabled() {
		return nil
	}
	t := r.Header.Get(IdentityHeader)
	if t == "" {
		return nil
	}
	id, err := v.Verify(t)
	if err != nil {
		return nil
	}
	return id
}

var jwtHeader = base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))

// Verify checks the signature (HS256), issuer, audience, expiry and role.
func (v *IdentityVerifier) Verify(token string) (*Identity, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a JWT")
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac(v.secret, parts[0]+"."+parts[1])) {
		return nil, errors.New("bad signature")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("bad header")
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(hb, &h) != nil || h.Alg != "HS256" {
		return nil, errors.New("algorithm must be HS256")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("bad payload")
	}
	var id Identity
	if err := json.Unmarshal(pb, &id); err != nil {
		return nil, errors.New("bad payload")
	}
	now := v.now()
	switch {
	case id.Issuer != Issuer:
		return nil, errors.New("wrong issuer")
	case id.Audience != v.instance:
		return nil, errors.New("token is for another instance")
	case now.Unix() > id.Expires+int64(clockSkew.Seconds()):
		return nil, errors.New("token expired")
	case id.IssuedAt > now.Add(clockSkew).Unix():
		return nil, errors.New("token from the future")
	case id.Subject == "" || !consoleRoles[id.Role]:
		return nil, errors.New("no user or role")
	case id.ProductRole != "" && !productRoles[id.ProductRole]:
		return nil, errors.New("unknown product role")
	}
	return &id, nil
}

// Sign makes a token as the console does (tests and tools); productRole may be empty.
func Sign(secret []byte, aud, user, role, productRole string, now time.Time, ttl time.Duration) string {
	b, _ := json.Marshal(Identity{Issuer: Issuer, Audience: aud, Subject: user, Role: role, ProductRole: productRole,
		IssuedAt: now.Unix(), Expires: now.Add(ttl).Unix()})
	in := jwtHeader + "." + base64.RawURLEncoding.EncodeToString(b)
	return in + "." + base64.RawURLEncoding.EncodeToString(mac(secret, in))
}

func mac(secret []byte, s string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// Embedded reports a page shown inside the console's shell: the proxy sent
// X-Idnteq-Embed: 1, or the URL has ?embed=1. Such a page hides its own top
// bar and navigation.
func Embedded(r *http.Request) bool {
	return r.Header.Get(EmbedHeader) == "1" || r.URL.Query().Get("embed") == "1"
}

var prefixRE = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+$`)

// Prefix is the path the engine is served under: "" standalone,
// "/p/<instance>" behind the console's proxy.
func Prefix(r *http.Request) string {
	p := strings.TrimSuffix(r.Header.Get(PrefixHeader), "/")
	if !prefixRE.MatchString(p) {
		return ""
	}
	return p
}

// Manifest says who the engine is and what it offers.
type Manifest struct {
	Contract     int      `json:"contract"`
	Product      string   `json:"product"`
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Commit       string   `json:"commit,omitempty"`
	Instance     string   `json:"instance"`
	Stages       []string `json:"stages"`
	Capabilities []string `json:"capabilities"`
	Pages        []Page   `json:"pages"`
	Widgets      []Widget `json:"widgets"`
}

// Page is one of the engine's pages, by function.
type Page struct {
	Function string `json:"function"`
	Label    string `json:"label"`
	Path     string `json:"path"`
	Role     string `json:"role,omitempty"`
	// Roles are product roles that may also open the page (contract 2).
	Roles []string `json:"roles,omitempty"`
}

// Widget is a custom element in /ui/widgets.js.
type Widget struct {
	Tag        string   `json:"tag"`
	Name       string   `json:"name"`
	Size       string   `json:"size"`
	Attributes []string `json:"attributes,omitempty"`
}
