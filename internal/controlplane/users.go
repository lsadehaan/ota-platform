package controlplane

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/crypto/argon2"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

// Console sign-in: named users with a password (argon2id) and a session
// cookie. Machines use API keys; the IDNTEQ console forwards its own users in
// a signed header (auth.go).

const (
	sessionCookie   = "ota_session"
	sessionLifetime = 12 * time.Hour // from sign-in
	sessionIdle     = 2 * time.Hour  // without a request
	minPassword     = 12
	maxPassword     = 256
)

var usernameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._@-]{1,63}$`)

// ---- passwords ----

const (
	argonTime    = 2
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 2
	argonKeyLen  = 32
)

func hashPassword(pw string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	sum := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(sum)), nil
}

func checkPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m uint32
	var t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// dummyHash is checked when the user does not exist, so a wrong name takes
// as long as a wrong password.
var dummyHash, _ = hashPassword("not a password of anyone")

func passwordProblem(pw string) error {
	n := utf8.RuneCountInString(pw)
	switch {
	case n < minPassword:
		return errInvalid("The password needs at least %d characters.", minPassword)
	case len(pw) > maxPassword:
		return errInvalid("The password is longer than %d bytes.", maxPassword)
	}
	return nil
}

// ---- sign-in limits ----

// signInLimiter slows down password guessing: per user name, a growing pause
// after 5 failures; per address, a pause after 20 failures in 10 minutes.
type signInLimiter struct {
	mu   sync.Mutex
	user map[string]*failures
	addr map[string]*failures
}

type failures struct {
	n     int
	first time.Time
	until time.Time
}

func newSignInLimiter() *signInLimiter {
	return &signInLimiter{user: map[string]*failures{}, addr: map[string]*failures{}}
}

// wait returns how long sign-in is closed for this user name or address.
func (l *signInLimiter) wait(user, addr string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	var d time.Duration
	for _, f := range []*failures{l.user[user], l.addr[addr]} {
		if f != nil && f.until.After(now) {
			d = max(d, f.until.Sub(now))
		}
	}
	return d
}

func (l *signInLimiter) fail(user, addr string, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.user) > 100000 || len(l.addr) > 100000 {
		l.user, l.addr = map[string]*failures{}, map[string]*failures{}
	}
	u := l.user[user]
	if u == nil {
		u = &failures{first: now}
		l.user[user] = u
	}
	u.n++
	if u.n >= 5 {
		pause := time.Duration(1<<min(u.n-5, 4)) * time.Minute // 1, 2, 4, 8, 16 minutes
		u.until = now.Add(pause)
	}
	a := l.addr[addr]
	if a == nil || now.Sub(a.first) > 10*time.Minute {
		a = &failures{first: now}
		l.addr[addr] = a
	}
	a.n++
	if a.n >= 20 {
		a.until = now.Add(10 * time.Minute)
	}
}

func (l *signInLimiter) succeed(user string) {
	l.mu.Lock()
	delete(l.user, user)
	l.mu.Unlock()
}

// ---- sessions ----

func secureRequest(c *gin.Context) bool {
	return c.Request.TLS != nil || strings.EqualFold(c.GetHeader("X-Forwarded-Proto"), "https")
}

func (a *API) setSessionCookie(c *gin.Context, token string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: sessionCookie, Value: token, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: secureRequest(c), SameSite: http.SameSiteStrictMode,
	})
}

// startSession signs the user in: a new session row and its cookie.
func (a *API) startSession(c *gin.Context, u db.User) error {
	token, err := newSecret("")
	if err != nil {
		return err
	}
	ctx := c.Request.Context()
	// user_id first: GORM would expand a byte slice right after "(" as a list.
	if err := a.db.WithContext(ctx).Exec(`INSERT INTO user_sessions (user_id, token_hash, expires_at, remote_addr)
		VALUES (?, ?, ?, ?)`, u.ID, hashToken(token), time.Now().Add(sessionLifetime), c.ClientIP()).Error; err != nil {
		return err
	}
	if err := a.db.WithContext(ctx).Exec(`UPDATE users SET last_sign_in_at = now() WHERE id = ?`, u.ID).Error; err != nil {
		return err
	}
	a.setSessionCookie(c, token, int(sessionLifetime.Seconds()))
	return nil
}

type sessionRow struct {
	UserID     uuid.UUID `gorm:"column:user_id"`
	LastSeenAt time.Time `gorm:"column:last_seen_at"`
	ExpiresAt  time.Time `gorm:"column:expires_at"`
}

// sessionPrincipal resolves a session cookie; nil when the session is
// unknown, expired, idle too long or its user is disabled.
func (a *API) sessionPrincipal(c *gin.Context, token string) (*principal, error) {
	ctx := c.Request.Context()
	h := hashToken(token)
	var rows []sessionRow
	if err := a.db.WithContext(ctx).Raw(`SELECT user_id, last_seen_at, expires_at FROM user_sessions WHERE token_hash = ?`, h).
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	now := time.Now()
	if len(rows) == 0 || now.After(rows[0].ExpiresAt) || now.Sub(rows[0].LastSeenAt) > sessionIdle {
		if len(rows) > 0 {
			_ = a.db.WithContext(ctx).Exec(`DELETE FROM user_sessions WHERE token_hash = ?`, h).Error
		}
		return nil, nil
	}
	var u db.User
	if err := a.db.WithContext(ctx).Where("id = ?", rows[0].UserID).Limit(1).Find(&u).Error; err != nil {
		return nil, err
	}
	if u.ID == uuid.Nil || u.DisabledAt != nil {
		return nil, nil
	}
	if now.Sub(rows[0].LastSeenAt) > keyUseInterval {
		if err := a.db.WithContext(ctx).Exec(`UPDATE user_sessions SET last_seen_at = now() WHERE token_hash = ?`, h).Error; err != nil {
			a.logger.Warn("update session last_seen_at", zap.Error(err))
		}
	}
	p := userPrincipal(u)
	p.sessionHash = h
	return &p, nil
}

func userPrincipal(u db.User) principal {
	p := newPrincipal(kindUser, u.ID.String(), u.Username, u.Role)
	p.DisplayName = u.DisplayName
	p.MustChangePassword = u.MustChangePassword
	return p
}

// endSessions signs a user out everywhere, except the session keep (nil: all).
func (a *API) endSessions(tx *gorm.DB, userID uuid.UUID, keep []byte) error {
	if keep != nil {
		return tx.Exec(`DELETE FROM user_sessions WHERE user_id = ? AND token_hash <> ?`, userID, keep).Error
	}
	return tx.Exec(`DELETE FROM user_sessions WHERE user_id = ?`, userID).Error
}

// ---- sign-in, sign-out, first admin ----

type authStatus struct {
	// Users: at least one user exists. Without users the sign-in page offers
	// to create the first admin with the engine's API key.
	Users bool `json:"users"`
}

func (a *API) getAuthStatus(c *gin.Context) {
	var n int64
	if err := a.db.WithContext(c.Request.Context()).Model(&db.User{}).Limit(1).Count(&n).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, authStatus{Users: n > 0})
}

func (a *API) signIn(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	name := strings.ToLower(strings.TrimSpace(req.Username))
	now := time.Now()
	if d := a.signIns.wait(name, c.ClientIP(), now); d > 0 {
		a.auditAuth(c, "auth.sign_in", name, "denied", http.StatusTooManyRequests, "Sign-in paused after failed attempts")
		c.Header("Retry-After", fmt.Sprint(int(d.Seconds())+1))
		errorResponse(c, http.StatusTooManyRequests, fmt.Sprintf("Too many failed sign-ins. Try again in %s.", roundWait(d)))
		return
	}
	var u db.User
	if err := a.db.WithContext(c.Request.Context()).Where("username = ?", name).Limit(1).Find(&u).Error; err != nil {
		a.fail(c, err)
		return
	}
	hash := u.PasswordHash
	if u.ID == uuid.Nil {
		hash = dummyHash
	}
	if !checkPassword(hash, req.Password) || u.ID == uuid.Nil || u.DisabledAt != nil {
		a.signIns.fail(name, c.ClientIP(), now)
		a.auditAuth(c, "auth.sign_in", name, "denied", http.StatusUnauthorized, "Wrong user name or password, or the user is disabled")
		errorResponse(c, http.StatusUnauthorized, "The user name or password is wrong.")
		return
	}
	a.signIns.succeed(name)
	if err := a.startSession(c, u); err != nil {
		a.fail(c, err)
		return
	}
	p := userPrincipal(u)
	c.Set(principalKey, p)
	a.auditAuth(c, "auth.sign_in", name, "ok", http.StatusOK, "")
	single(c, http.StatusOK, p)
}

func roundWait(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d seconds", int(d.Seconds())+1)
	}
	return fmt.Sprintf("%d minutes", int(d.Minutes())+1)
}

func (a *API) signOut(c *gin.Context) {
	p := currentPrincipal(c)
	if p.sessionHash != nil {
		if err := a.db.WithContext(c.Request.Context()).Exec(`DELETE FROM user_sessions WHERE token_hash = ?`, p.sessionHash).Error; err != nil {
			a.fail(c, err)
			return
		}
	}
	a.setSessionCookie(c, "", -1)
	c.Status(http.StatusNoContent)
}

// setupFirstAdmin creates the first user, an admin, when there is none. It
// needs an admin API key (the engine's API_KEY on a new installation).
func (a *API) setupFirstAdmin(c *gin.Context) {
	var req struct {
		APIKey      string `json:"api_key"`
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Password    string `json:"password"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	key := a.adminKeyPrincipal(c, strings.TrimSpace(req.APIKey))
	if key == nil {
		a.auditAuth(c, "auth.setup", req.Username, "denied", http.StatusForbidden, "First admin: no admin API key")
		errorResponse(c, http.StatusForbidden, "That is not an admin API key of this engine.")
		return
	}
	c.Set(principalKey, *key)
	u, err := a.newUser(req.Username, req.DisplayName, RoleAdmin, req.Password, key.actor())
	if err != nil {
		a.fail(c, err)
		return
	}
	u.MustChangePassword = false
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		// Only while there is no user; the lock makes two setups wait for each other.
		if err := tx.Exec(`LOCK TABLE users IN EXCLUSIVE MODE`).Error; err != nil {
			return err
		}
		var n int64
		if err := tx.Model(&db.User{}).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return errConflict("There are users already; sign in, and ask an admin for an account.")
		}
		return tx.Create(&u).Error
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := a.startSession(c, u); err != nil {
		a.fail(c, err)
		return
	}
	auditObject(c, "user", u.ID.String(), "First admin "+u.Username)
	single(c, http.StatusCreated, userPrincipal(u))
}

// adminKeyPrincipal checks an API key given in a request body.
func (a *API) adminKeyPrincipal(c *gin.Context, key string) *principal {
	if key == "" {
		return nil
	}
	if a.bootstrapKey != "" && subtle.ConstantTimeCompare([]byte(key), []byte(a.bootstrapKey)) == 1 {
		p := newPrincipal(kindKey, bootstrapKeyName, bootstrapKeyName, RoleAdmin)
		return &p
	}
	var k db.APIKey
	if err := a.db.WithContext(c.Request.Context()).Where("key_hash = ? AND revoked_at IS NULL", hashToken(key)).Limit(1).Find(&k).Error; err != nil || k.ID == uuid.Nil {
		return nil
	}
	if k.Role != RoleAdmin {
		return nil
	}
	p := newPrincipal(kindKey, k.ID.String(), k.Name, k.Role)
	return &p
}

// ---- own password ----

func (a *API) changeOwnPassword(c *gin.Context) {
	p := currentPrincipal(c)
	if p.Kind != kindUser {
		a.fail(c, errConflict("Only console users have a password here."))
		return
	}
	var req struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	id := uuid.MustParse(p.ID)
	var u db.User
	if err := a.db.WithContext(c.Request.Context()).First(&u, "id = ?", id).Error; err != nil {
		a.fail(c, err)
		return
	}
	if !checkPassword(u.PasswordHash, req.Current) {
		a.signIns.fail(u.Username, c.ClientIP(), time.Now())
		a.fail(c, errInvalid("The current password is wrong."))
		return
	}
	if err := passwordProblem(req.New); err != nil {
		a.fail(c, err)
		return
	}
	if req.New == req.Current {
		a.fail(c, errInvalid("Choose a password that differs from the current one."))
		return
	}
	hash, err := hashPassword(req.New)
	if err != nil {
		a.fail(c, err)
		return
	}
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE users SET password_hash = ?, must_change_password = false, updated_at = now() WHERE id = ?`, hash, id).Error; err != nil {
			return err
		}
		return a.endSessions(tx, id, p.sessionHash)
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	auditObject(c, "user", p.ID, "Own password of "+u.Username)
	u.MustChangePassword = false
	single(c, http.StatusOK, userPrincipal(u))
}

// ---- users (admin) ----

type userView struct {
	ID                 uuid.UUID  `json:"id"`
	Username           string     `json:"username"`
	DisplayName        string     `json:"display_name"`
	Role               string     `json:"role"`
	MustChangePassword bool       `json:"must_change_password"`
	CreatedBy          *string    `json:"created_by"`
	CreatedAt          time.Time  `json:"created_at"`
	LastSignInAt       *time.Time `json:"last_sign_in_at"`
	DisabledAt         *time.Time `json:"disabled_at"`
}

func viewUser(u db.User) userView {
	return userView{ID: u.ID, Username: u.Username, DisplayName: u.DisplayName, Role: u.Role,
		MustChangePassword: u.MustChangePassword, CreatedBy: u.CreatedBy, CreatedAt: u.CreatedAt.UTC(),
		LastSignInAt: utcPtr(u.LastSignInAt), DisabledAt: utcPtr(u.DisabledAt)}
}

func (a *API) listUsers(c *gin.Context) {
	var users []db.User
	if err := a.db.WithContext(c.Request.Context()).Order("disabled_at IS NOT NULL, username").Find(&users).Error; err != nil {
		a.fail(c, err)
		return
	}
	out := make([]userView, 0, len(users))
	for _, u := range users {
		out = append(out, viewUser(u))
	}
	single(c, http.StatusOK, out)
}

// newUser validates and builds a user; the password must be changed at the
// first sign-in.
func (a *API) newUser(username, displayName, role, password, createdBy string) (db.User, error) {
	name := strings.ToLower(strings.TrimSpace(username))
	if !usernameRE.MatchString(name) {
		return db.User{}, errInvalid("The user name needs 2 to 64 characters: lower-case letters, digits and . _ @ -, starting with a letter or digit.")
	}
	if !validRole(role) {
		return db.User{}, errBadRole()
	}
	if err := passwordProblem(password); err != nil {
		return db.User{}, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return db.User{}, err
	}
	return db.User{ID: uuid.New(), Username: name, DisplayName: strings.TrimSpace(displayName), Role: role,
		PasswordHash: hash, MustChangePassword: true, CreatedBy: &createdBy}, nil
}

func (a *API) createUser(c *gin.Context) {
	var req struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
		Password    string `json:"password"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	u, err := a.newUser(req.Username, req.DisplayName, req.Role, req.Password, currentPrincipal(c).actor())
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Create(&u).Error; err != nil {
		if isUniqueViolation(err, "users_username_key") {
			a.fail(c, errConflict("A user named %q exists already.", u.Username))
			return
		}
		a.fail(c, err)
		return
	}
	auditObject(c, "user", u.ID.String(), "User "+u.Username+" ("+roleLabel(u.Role)+")")
	single(c, http.StatusCreated, viewUser(u))
}

// updateUser changes the name, role, disabled state or password. A new role,
// disabling and a password reset sign the user out everywhere.
func (a *API) updateUser(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req struct {
		DisplayName *string `json:"display_name"`
		Role        *string `json:"role"`
		Disabled    *bool   `json:"disabled"`
		Password    *string `json:"password"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	me := currentPrincipal(c)
	var changes []string
	var out db.User
	err = a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		var u db.User
		if err := tx.Raw(`SELECT * FROM users WHERE id = ? FOR UPDATE`, id).Scan(&u).Error; err != nil {
			return err
		}
		if u.ID == uuid.Nil {
			return errNotFound("No user with this ID.")
		}
		signOut := false
		if req.DisplayName != nil {
			u.DisplayName = strings.TrimSpace(*req.DisplayName)
			changes = append(changes, "name")
		}
		if req.Role != nil && *req.Role != u.Role {
			if !validRole(*req.Role) {
				return errBadRole()
			}
			changes = append(changes, "role "+roleLabel(u.Role)+" to "+roleLabel(*req.Role))
			u.Role = *req.Role
			signOut = true
		}
		if req.Disabled != nil && *req.Disabled != (u.DisabledAt != nil) {
			if *req.Disabled {
				if me.Kind == kindUser && me.ID == u.ID.String() {
					return errConflict("You cannot disable yourself.")
				}
				now := time.Now()
				u.DisabledAt = &now
				changes = append(changes, "disabled")
				signOut = true
			} else {
				u.DisabledAt = nil
				changes = append(changes, "enabled")
			}
		}
		if req.Password != nil {
			if err := passwordProblem(*req.Password); err != nil {
				return err
			}
			hash, err := hashPassword(*req.Password)
			if err != nil {
				return err
			}
			u.PasswordHash = hash
			u.MustChangePassword = true
			changes = append(changes, "password reset")
			signOut = true
		}
		if len(changes) == 0 {
			out = u
			return nil
		}
		if err := tx.Exec(`UPDATE users SET display_name = ?, role = ?, disabled_at = ?, password_hash = ?,
			must_change_password = ?, updated_at = now() WHERE id = ?`,
			u.DisplayName, u.Role, u.DisabledAt, u.PasswordHash, u.MustChangePassword, u.ID).Error; err != nil {
			return err
		}
		var admins int64
		if err := tx.Model(&db.User{}).Where("role = ? AND disabled_at IS NULL", RoleAdmin).Count(&admins).Error; err != nil {
			return err
		}
		if admins == 0 {
			return errConflict("At least one enabled admin must stay.")
		}
		if signOut {
			if err := a.endSessions(tx, u.ID, nil); err != nil {
				return err
			}
		}
		out = u
		return nil
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	if len(changes) > 0 {
		auditObject(c, "user", out.ID.String(), "User "+out.Username+": "+strings.Join(changes, ", "))
	}
	single(c, http.StatusOK, viewUser(out))
}
