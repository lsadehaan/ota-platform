package controlplane

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

// Scopes: read < operate < admin.
const (
	scopeRead    = "read"
	scopeOperate = "operate"
	scopeAdmin   = "admin"
)

var scopeRank = map[string]int{scopeRead: 1, scopeOperate: 2, scopeAdmin: 3}

const (
	keyPrefix        = "otap_"
	bootstrapKeyName = "bootstrap"
	principalKey     = "ota.principal"
	keyUseInterval   = time.Minute
)

// principal is the API key a request was made with.
type principal struct {
	ID    string `json:"id"` // key UUID, or "bootstrap"
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

func currentPrincipal(c *gin.Context) principal {
	if p, ok := c.Get(principalKey); ok {
		return p.(principal)
	}
	return principal{}
}

func hashKey(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// requestKey returns the key from "Authorization: Bearer"; on /ws also from
// ?token=.
func requestKey(c *gin.Context) string {
	if auth := c.GetHeader("Authorization"); auth != "" {
		if token, ok := strings.CutPrefix(auth, "Bearer "); ok {
			return strings.TrimSpace(token)
		}
		return ""
	}
	if c.FullPath() == "/ws" {
		return c.Query("token")
	}
	return ""
}

// authenticate resolves the request's key to a principal or answers 401.
func (a *API) authenticate(c *gin.Context) {
	key := requestKey(c)
	if key == "" {
		errorResponse(c, http.StatusUnauthorized, "An API key is required (Authorization: Bearer <key>).")
		return
	}
	if a.bootstrapKey != "" && subtle.ConstantTimeCompare([]byte(key), []byte(a.bootstrapKey)) == 1 {
		c.Set(principalKey, principal{ID: bootstrapKeyName, Name: bootstrapKeyName, Scope: scopeAdmin})
		c.Next()
		return
	}
	var rows []db.APIKey
	if err := a.db.WithContext(c.Request.Context()).Where("key_hash = ?", hashKey(key)).Limit(1).Find(&rows).Error; err != nil {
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
	c.Set(principalKey, principal{ID: k.ID.String(), Name: k.Name, Scope: k.Scope})
	c.Next()
}

// touchKey sets last_used_at at most once a minute per key.
func (a *API) touchKey(c *gin.Context, id uuid.UUID) {
	now := time.Now()
	a.keyUseMu.Lock()
	last, seen := a.keyUseSeen[id]
	if seen && now.Sub(last) < keyUseInterval {
		a.keyUseMu.Unlock()
		return
	}
	a.keyUseSeen[id] = now
	a.keyUseMu.Unlock()
	if err := a.db.WithContext(c.Request.Context()).Exec(
		"UPDATE api_keys SET last_used_at = now() WHERE id = ?", id).Error; err != nil {
		a.logger.Warn("update api key last_used_at", zap.Error(err))
	}
}

// require answers 403 unless the principal's scope is at least scope.
func (a *API) require(scope string) gin.HandlerFunc {
	return func(c *gin.Context) {
		p := currentPrincipal(c)
		if scopeRank[p.Scope] < scopeRank[scope] {
			errorResponse(c, http.StatusForbidden, "This needs a key with the "+scope+" scope; this key has "+p.Scope+".")
			return
		}
		c.Next()
	}
}

func (a *API) getMe(c *gin.Context) {
	single(c, http.StatusOK, currentPrincipal(c))
}

// ---- keys ----

type apiKeyView struct {
	ID         uuid.UUID  `json:"id"`
	Name       string     `json:"name"`
	Scope      string     `json:"scope"`
	Prefix     string     `json:"prefix"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
}

func keyView(k db.APIKey) apiKeyView {
	return apiKeyView{ID: k.ID, Name: k.Name, Scope: k.Scope, Prefix: k.Prefix, CreatedAt: k.CreatedAt.UTC(),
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

func newKeySecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return keyPrefix + base64.RawURLEncoding.EncodeToString(b), nil
}

func (a *API) createKey(c *gin.Context) {
	var req struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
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
	if _, ok := scopeRank[req.Scope]; !ok {
		a.fail(c, errInvalid("scope must be read, operate or admin."))
		return
	}
	secret, err := newKeySecret()
	if err != nil {
		a.fail(c, err)
		return
	}
	creator := currentPrincipal(c).Name
	k := db.APIKey{ID: uuid.New(), Name: req.Name, Prefix: secret[:8], KeyHash: hashKey(secret), Scope: req.Scope, CreatedBy: &creator}
	if err := a.db.WithContext(c.Request.Context()).Create(&k).Error; err != nil {
		if isUniqueViolation(err, "api_keys_name_key") {
			a.fail(c, errConflict("A key named %q already exists.", req.Name))
			return
		}
		a.fail(c, err)
		return
	}
	v := keyView(k)
	single(c, http.StatusCreated, gin.H{
		"id": v.ID, "name": v.Name, "scope": v.Scope, "prefix": v.Prefix, "created_at": v.CreatedAt, "key": secret,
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
	single(c, http.StatusOK, keyView(k))
}
