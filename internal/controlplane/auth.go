package controlplane

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

// Roles, the same for users, API keys and the console's identity header:
//
//	viewer         sees everything except keys and the audit trail
//	operator       runs campaigns; edits cards, groups, scripts and CAP files without keys
//	key_custodian  writes and imports card keys; sees key import history
//	admin          everything: profiles, users, API keys, location tables, the audit trail
const (
	RoleViewer       = "viewer"
	RoleOperator     = "operator"
	RoleKeyCustodian = "key_custodian"
	RoleAdmin        = "admin"
)

// Roles lists the roles in the order the console shows them.
var Roles = []string{RoleViewer, RoleOperator, RoleKeyCustodian, RoleAdmin}

// Permissions a route can require.
const (
	permRead    = "read"
	permOperate = "operate"
	permKeys    = "keys"
	permAdmin   = "admin"
)

var rolePerms = map[string][]string{
	RoleViewer:       {permRead},
	RoleOperator:     {permRead, permOperate},
	RoleKeyCustodian: {permRead, permKeys},
	RoleAdmin:        {permRead, permOperate, permKeys, permAdmin},
}

func validRole(r string) bool { _, ok := rolePerms[r]; return ok }

func roleAllows(role, perm string) bool { return slices.Contains(rolePerms[role], perm) }

// Principal kinds.
const (
	kindUser    = "user"    // signed in to the console with a password
	kindKey     = "key"     // API key (machines; "bootstrap" is API_KEY)
	kindConsole = "console" // a user of the IDNTEQ console, from its signed identity header
)

const (
	keyPrefix        = "otap_"
	bootstrapKeyName = "bootstrap"
	principalKey     = "ota.principal"
	keyUseInterval   = time.Minute
	// csrfHeader must be on every state-changing request made with the
	// session cookie or the console's identity: a page on another site cannot
	// set it without a CORS preflight the engine does not allow.
	csrfHeader = "X-Requested-With"
)

// principal is who a request was made by.
type principal struct {
	Kind        string   `json:"kind"`
	ID          string   `json:"id"` // user or key UUID, "bootstrap", or the console's user name
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name,omitempty"`
	Role        string   `json:"role"`
	Permissions []string `json:"permissions"`
	// MustChangePassword: the user signed in with a password an admin set;
	// until it is changed only /me, /me/password and sign-out answer.
	MustChangePassword bool `json:"must_change_password,omitempty"`

	sessionHash []byte
}

func newPrincipal(kind, id, name, role string) principal {
	return principal{Kind: kind, ID: id, Name: name, Role: role, Permissions: rolePerms[role]}
}

// actor is the principal's name as stored in created_by columns and the
// audit trail: the user name, "key:<name>" or "console:<name>".
func (p principal) actor() string {
	switch p.Kind {
	case kindKey:
		return "key:" + p.Name
	case kindConsole:
		return "console:" + p.Name
	}
	return p.Name
}

func currentPrincipal(c *gin.Context) principal {
	if p, ok := c.Get(principalKey); ok {
		return p.(principal)
	}
	return principal{}
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// bearerToken returns the key from "Authorization: Bearer"; on /ws also from
// ?token=. ok is false for an Authorization header of another kind.
func bearerToken(c *gin.Context) (token string, ok bool) {
	if auth := c.GetHeader("Authorization"); auth != "" {
		t, found := strings.CutPrefix(auth, "Bearer ")
		return strings.TrimSpace(t), found
	}
	if c.FullPath() == "/ws" {
		return c.Query("token"), true
	}
	return "", true
}

// authenticate resolves the request to a principal or answers 401. In order:
// an API key (Authorization: Bearer), the console's identity header (when
// OTA_IDENTITY_SECRET is set), the console session cookie.
func (a *API) authenticate(c *gin.Context) {
	key, ok := bearerToken(c)
	if !ok {
		errorResponse(c, http.StatusUnauthorized, "Use Authorization: Bearer <API key>.")
		return
	}
	if key != "" {
		a.authenticateKey(c, key)
		return
	}
	if id := a.identity.From(c.Request); id != nil {
		if !a.csrfOK(c) {
			return
		}
		c.Set(principalKey, newPrincipal(kindConsole, id.Subject, id.Subject, id.EngineRole()))
		c.Next()
		return
	}
	if token, err := c.Cookie(sessionCookie); err == nil && token != "" {
		p, err := a.sessionPrincipal(c, token)
		if err != nil {
			a.fail(c, err)
			return
		}
		if p == nil {
			errorResponse(c, http.StatusUnauthorized, "Your session has ended. Sign in again.")
			return
		}
		if !a.csrfOK(c) {
			return
		}
		if p.MustChangePassword && !passwordChangeAllowed(c) {
			errorResponse(c, http.StatusForbidden, "Change your password before you go on.")
			return
		}
		c.Set(principalKey, *p)
		c.Next()
		return
	}
	errorResponse(c, http.StatusUnauthorized, "Sign in, or send an API key (Authorization: Bearer <key>).")
}

// csrfOK checks the request header that a cross-site form cannot send.
func (a *API) csrfOK(c *gin.Context) bool {
	switch c.Request.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if c.GetHeader(csrfHeader) == "" {
		errorResponse(c, http.StatusForbidden, "This request needs the "+csrfHeader+" header.")
		return false
	}
	return true
}

func passwordChangeAllowed(c *gin.Context) bool {
	switch c.FullPath() {
	case "/api/v1/me", "/api/v1/me/password", "/api/v1/auth/sign-out":
		return true
	}
	return false
}

func (a *API) authenticateKey(c *gin.Context, key string) {
	if a.bootstrapKey != "" && subtle.ConstantTimeCompare([]byte(key), []byte(a.bootstrapKey)) == 1 {
		c.Set(principalKey, newPrincipal(kindKey, bootstrapKeyName, bootstrapKeyName, RoleAdmin))
		c.Next()
		return
	}
	var rows []db.APIKey
	if err := a.db.WithContext(c.Request.Context()).Where("key_hash = ?", hashToken(key)).Limit(1).Find(&rows).Error; err != nil {
		a.fail(c, err)
		return
	}
	if len(rows) == 0 || rows[0].RevokedAt != nil {
		a.logger.Warn("rejected API key", zap.String("remote_addr", c.ClientIP()), zap.String("path", c.Request.URL.Path))
		errorResponse(c, http.StatusUnauthorized, "The API key is unknown or revoked.")
		return
	}
	k := rows[0]
	a.touchKey(c, k.ID)
	c.Set(principalKey, newPrincipal(kindKey, k.ID.String(), k.Name, k.Role))
	c.Next()
}

// touchKey sets last_used_at at most once a minute per key.
func (a *API) touchKey(c *gin.Context, id uuid.UUID) {
	if !a.useDue(id) {
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Exec(
		"UPDATE api_keys SET last_used_at = now() WHERE id = ?", id).Error; err != nil {
		a.logger.Warn("update api key last_used_at", zap.Error(err))
	}
}

// useDue reports whether id was last marked as used over a minute ago, and
// marks it.
func (a *API) useDue(id uuid.UUID) bool {
	now := time.Now()
	a.keyUseMu.Lock()
	defer a.keyUseMu.Unlock()
	if last, seen := a.keyUseSeen[id]; seen && now.Sub(last) < keyUseInterval {
		return false
	}
	a.keyUseSeen[id] = now
	return true
}

// require answers 403 unless the principal's role has the permission.
func (a *API) require(perm string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p := currentPrincipal(c)
		if !roleAllows(p.Role, perm) {
			errorResponse(c, http.StatusForbidden, permissionText(perm, p.Role))
			return
		}
		c.Next()
	}
}

// requireAny answers 403 unless the role has one of the permissions (card
// writes: operate without keys, keys with them; the handler checks which).
func (a *API) requireAny(perms ...string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p := currentPrincipal(c)
		for _, perm := range perms {
			if roleAllows(p.Role, perm) {
				c.Next()
				return
			}
		}
		errorResponse(c, http.StatusForbidden, permissionText(perms[0], p.Role))
	}
}

func permissionText(perm, role string) string {
	need := map[string]string{
		permRead:    "a signed-in role",
		permOperate: "the operator or admin role",
		permKeys:    "the key custodian or admin role",
		permAdmin:   "the admin role",
	}[perm]
	return "This needs " + need + "; you have " + roleLabel(role) + "."
}

func roleLabel(role string) string {
	if role == "" {
		return "no role"
	}
	return strings.ReplaceAll(role, "_", " ")
}

func (a *API) getMe(c *gin.Context) {
	single(c, http.StatusOK, currentPrincipal(c))
}

// ---- API keys ----

type apiKeyView struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Role       string     `json:"role"`
	Prefix     string     `json:"prefix"`
	CreatedBy  *string    `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

func keyView(k db.APIKey) apiKeyView {
	return apiKeyView{ID: k.ID, Name: k.Name, Role: k.Role, Prefix: k.Prefix, CreatedBy: k.CreatedBy, CreatedAt: k.CreatedAt.UTC(),
		LastUsedAt: utcPtr(k.LastUsedAt), RevokedAt: utcPtr(k.RevokedAt)}
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (a *API) listKeys(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	var total int64
	var keys []db.APIKey
	q := a.db.WithContext(c.Request.Context()).Model(&db.APIKey{})
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	if err := q.Order("created_at DESC").Offset(p.offset()).Limit(p.Size).Find(&keys).Error; err != nil {
		a.fail(c, err)
		return
	}
	out := make([]apiKeyView, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyView(k))
	}
	listResponse(c, out, total, p)
}

func newSecret(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func errBadRole() error {
	return errInvalid("role must be viewer, operator, key_custodian or admin.")
}

func (a *API) createKey(c *gin.Context) {
	var req struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		a.fail(c, errInvalid("Give the key a name."))
		return
	}
	if req.Name == bootstrapKeyName {
		a.fail(c, errConflict("The name %q is reserved for the engine's API_KEY.", bootstrapKeyName))
		return
	}
	if !validRole(req.Role) {
		a.fail(c, errBadRole())
		return
	}
	secret, err := newSecret(keyPrefix)
	if err != nil {
		a.fail(c, err)
		return
	}
	creator := currentPrincipal(c).actor()
	k := db.APIKey{ID: uuid.New(), Name: req.Name, Prefix: secret[:8], KeyHash: hashToken(secret), Role: req.Role, CreatedBy: &creator}
	if err := a.db.WithContext(c.Request.Context()).Create(&k).Error; err != nil {
		if isUniqueViolation(err, "api_keys_name_key") {
			a.fail(c, errConflict("A key named %q already exists.", req.Name))
			return
		}
		a.fail(c, err)
		return
	}
	auditObject(c, "api_key", k.ID.String(), "API key "+k.Name+" ("+roleLabel(k.Role)+")")
	v := keyView(k)
	single(c, http.StatusCreated, gin.H{
		"id": v.ID, "name": v.Name, "role": v.Role, "prefix": v.Prefix, "created_at": v.CreatedAt, "key": secret,
	})
}

func (a *API) revokeKey(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if err := a.db.WithContext(ctx).Exec(
		"UPDATE api_keys SET revoked_at = now() WHERE id = ? AND revoked_at IS NULL", id).Error; err != nil {
		a.fail(c, err)
		return
	}
	var k db.APIKey
	if err := a.db.WithContext(ctx).First(&k, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			a.fail(c, errNotFound("No API key with this ID."))
			return
		}
		a.fail(c, err)
		return
	}
	auditObject(c, "api_key", k.ID.String(), "API key "+k.Name)
	single(c, http.StatusOK, keyView(k))
}
