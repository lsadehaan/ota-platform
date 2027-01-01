package controlplane

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
)

// Key derivation (docs/key-derivation.md): methods are scripts in versions,
// master keys are known by label. Admins only. No answer holds a key, except
// what test keys give.

// SetDerivation enables the endpoints of derivation methods and master keys.
func (a *API) SetDerivation(s *derive.Service) { a.derive = s }

func (a *API) registerDerivationRoutes(v1 *gin.RouterGroup, admin gin.HandlerFunc) {
	g := v1.Group("", admin, func(c *gin.Context) {
		if a.derive == nil {
			a.fail(c, errConflict("Key derivation is not available on this engine."))
		}
	})
	g.GET("/derivation-methods", a.listDerivationMethods)
	g.POST("/derivation-methods", a.createDerivationMethod)
	g.POST("/derivation-methods/dry-run", a.dryRunDerivation)
	g.GET("/derivation-methods/:id", a.getDerivationMethod)
	g.DELETE("/derivation-methods/:id", a.deleteDerivationMethod)
	g.GET("/derivation-methods/:id/versions", a.listDerivationVersions)
	g.POST("/derivation-methods/:id/versions", a.addDerivationVersion)
	g.GET("/derivation-methods/:id/versions/:version", a.getDerivationVersion)
	g.POST("/derivation-methods/:id/versions/:version/activate", a.activateDerivationVersion)
	g.GET("/master-keys", a.listMasterKeys)
	g.POST("/master-keys", a.addMasterKey)
	g.DELETE("/master-keys/:label", a.deleteMasterKey)
}

// maxDerivationBody: a script of 64 KiB and its vectors.
const maxDerivationBody = 1 << 20

func bindLimited(c *gin.Context, dst any) error {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDerivationBody)
	return bindJSON(c, dst)
}

// failDerivation answers with the status of a derive.Problem.
func (a *API) failDerivation(c *gin.Context, err error) {
	var p *derive.Problem
	if errors.As(err, &p) {
		switch p.Kind {
		case derive.Conflict:
			err = errConflict("%s", p.Msg)
		case derive.NotFound:
			err = errNotFound("%s", p.Msg)
		default:
			err = errInvalid("%s", p.Msg)
		}
	}
	a.fail(c, err)
}

func (a *API) listDerivationMethods(c *gin.Context) {
	ms, err := a.derive.Methods(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, ms)
}

func (a *API) createDerivationMethod(c *gin.Context) {
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		derive.Draft
	}
	if err := bindLimited(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	m, err := a.derive.CreateMethod(c.Request.Context(), strings.TrimSpace(req.Name), strings.TrimSpace(req.Description), &req.Draft, currentPrincipal(c).actor())
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "derivation_method", m.ID.String(), "Derivation method "+m.Name+" version 1, not active")
	single(c, http.StatusCreated, m)
}

func (a *API) getDerivationMethod(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	m, err := a.derive.Method(c.Request.Context(), id)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	single(c, http.StatusOK, m)
}

func (a *API) deleteDerivationMethod(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	m, err := a.derive.DeleteMethod(c.Request.Context(), id)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "derivation_method", id.String(), "Derivation method "+m.Name)
	single(c, http.StatusOK, gin.H{"id": id})
}

func (a *API) listDerivationVersions(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	vs, err := a.derive.Versions(c.Request.Context(), id)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	single(c, http.StatusOK, vs)
}

func (a *API) addDerivationVersion(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req derive.Draft
	if err := bindLimited(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.derive.AddVersion(c.Request.Context(), id, &req, currentPrincipal(c).actor())
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "derivation_method", id.String(), fmt.Sprintf("Version %d, not active", v.Version))
	auditDetails(c, map[string]any{"version": v.Version, "sha256": v.SHA256})
	single(c, http.StatusCreated, v)
}

func pathVersion(c *gin.Context) (int, error) {
	n, err := strconv.ParseInt(c.Param("version"), 10, 32)
	if err != nil || n < 1 {
		return 0, errBadRequest("version is not a valid version number.")
	}
	return int(n), nil
}

func (a *API) getDerivationVersion(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	n, err := pathVersion(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.derive.Version(c.Request.Context(), id, n)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

// activateDerivationVersion runs the version's test vectors: 200 and active,
// or 422 with the results and nothing changed.
func (a *API) activateDerivationVersion(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	n, err := pathVersion(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	results, ok, err := a.derive.Activate(ctx, id, n)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditDetails(c, map[string]any{"version": n})
	if !ok {
		msg := fmt.Sprintf("Version %d was not activated: a test vector failed.", n)
		auditObject(c, "derivation_method", id.String(), msg)
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{"error": msg, "details": results})
		return
	}
	m, err := a.derive.Method(ctx, id)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "derivation_method", id.String(), fmt.Sprintf("Derivation method %s version %d active", m.Name, n))
	single(c, http.StatusOK, gin.H{"method": m, "results": results})
}

// dryRunDerivation runs a script that is not stored, with test keys from the
// request.
func (a *API) dryRunDerivation(c *gin.Context) {
	var req derive.Draft
	if err := bindLimited(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	results, err := a.derive.DryRun(c.Request.Context(), &req)
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	single(c, http.StatusOK, results)
}

func (a *API) listMasterKeys(c *gin.Context) {
	ks, err := a.derive.MasterKeys(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, ks)
}

func (a *API) addMasterKey(c *gin.Context) {
	var req struct {
		Label     string              `json:"label"`
		Algorithm string              `json:"algorithm"`
		Provider  string              `json:"provider"`
		Value     string              `json:"value"`
		Wrapped   *keyImportTransport `json:"wrapped"`
		HSMLabel  string              `json:"hsm_label"`
		KCV       string              `json:"kcv"`
		KCVMethod string              `json:"kcv_method"`
	}
	if err := bindLimited(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	n := derive.NewMasterKey{Label: strings.TrimSpace(req.Label), Algorithm: req.Algorithm, Provider: req.Provider, HSMLabel: req.HSMLabel, KCVMethod: req.KCVMethod}
	if n.Provider == "" {
		n.Provider = derive.ProviderSoftware
	}
	var err error
	if n.KCV, err = parseHex(req.KCV); err != nil {
		a.fail(c, errInvalid("kcv is not hex."))
		return
	}
	if req.Value != "" {
		if n.Value, err = parseHex(req.Value); err != nil {
			a.fail(c, errInvalid("value is not hex."))
			return
		}
	}
	if req.Wrapped != nil {
		ct, err := parseHex(req.Wrapped.Ciphertext)
		if err != nil || len(ct) == 0 {
			a.fail(c, errInvalid("wrapped.ciphertext is not hex."))
			return
		}
		n.Wrapped = &keystore.TransportWrapped{TransportKeyRef: req.Wrapped.TransportKey, Alg: req.Wrapped.Alg, Ciphertext: ct}
	}
	info, err := a.derive.AddMasterKey(c.Request.Context(), n, currentPrincipal(c).actor())
	if err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "master_key", info.Label, "Master key "+info.Label+" ("+info.Algorithm+", "+info.Provider+")")
	single(c, http.StatusCreated, info)
}

func (a *API) deleteMasterKey(c *gin.Context) {
	label := c.Param("label")
	if err := derive.CheckLabel(label); err != nil {
		a.fail(c, errNotFound("No master key with this label."))
		return
	}
	if err := a.derive.DeleteMasterKey(c.Request.Context(), label); err != nil {
		a.failDerivation(c, err)
		return
	}
	auditObject(c, "master_key", label, "Master key "+label)
	single(c, http.StatusOK, gin.H{"id": label})
}

// checkCardPSK resolves the card's PSK identities as the TLS terminator does
// and answers with the check value of each PSK, never the PSK. It shows a
// derivation that fails before a campaign does.
func (a *API) checkCardPSK(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if _, err := a.loadCard(ctx, id); err != nil {
		a.fail(c, err)
		return
	}
	res, err := a.scp81.CheckPSK(ctx, id.String())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, res)
}
