package controlplane

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/pprof"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/contrib/instrumentation/github.com/gin-gonic/gin/otelgin"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/cluster"
	"ota-platform/internal/db"
	"ota-platform/internal/derive"
	"ota-platform/internal/geo"
	"ota-platform/internal/integration"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/scp81"
)

// API owns the control-plane HTTP surface (docs/api-v1.md) and serves the
// web console.
type API struct {
	db          *gorm.DB
	campaign    *CampaignService
	query       QueryStore
	keys        *keystore.Store
	scp81       *scp81.Manager // nil: SCP81 disabled
	derive      *derive.Service
	geo         *geo.Service // nil: no campaign globe
	counterRead CounterReader
	wsHub       *WSHub
	logger      *zap.Logger

	bootstrapKey string        // API_KEY: in-memory admin key "bootstrap"
	webDir       string        // OTA_WEB_DIR: static console export
	runtime      runtimeConfig // served as /config.json
	instance     string        // OTA_INSTANCE: the instance id (manifest, metrics, identity audience)
	identity     *integration.IdentityVerifier
	signIns      *signInLimiter
	web          *webFiles // the console export, rewritten for the proxy prefix

	keyUseMu   sync.Mutex
	keyUseSeen map[uuid.UUID]time.Time // last_used_at writes, at most once a minute per key

	peers           *cluster.Peers // nil: tests without engines
	channelStats    ChannelStats
	work            CardWork              // nil: the debug pages leave it out
	waitingForPhone func() map[string]int // cards by campaign, of this engine
	throttle        *pipeline.Throttle    // nil: a changed throttle applies at the next read of the running campaigns
	windows         *pipeline.SendWindows // nil: a changed send window applies at the next read of the running campaigns
	counters        CounterEvicter        // nil: no counters cached in this process
	smsc            SMSCLink              // nil: no link to report
	linkGate        *pipeline.LinkGate    // nil: the switch applies at the next read by the engine
	queueDepth      func() int64
	metrics         http.Handler // nil: no /metrics
}

// NewAPI creates the API. It reads API_KEY, OTA_WEB_DIR, OTA_PRODUCT_NAME,
// OTA_SIM_VIEW_URL, OTA_LAB, OTA_INSTANCE (else OTEL_SERVICE_INSTANCE_ID) and
// OTA_IDENTITY_SECRET from the environment.
func NewAPI(database *gorm.DB, campaignSvc *CampaignService, queryStore QueryStore, keys *keystore.Store, counterRead CounterReader, wsHub *WSHub, logger *zap.Logger) (*API, error) {
	instance := integration.InstanceFromEnv()
	identity, err := integration.NewIdentityVerifier([]byte(os.Getenv("OTA_IDENTITY_SECRET")), instance)
	if err != nil {
		return nil, fmt.Errorf("OTA_IDENTITY_SECRET: %w", err)
	}
	runtime, err := runtimeConfigFromEnv()
	if err != nil {
		return nil, err
	}
	a := &API{
		db:           database,
		campaign:     campaignSvc,
		query:        queryStore,
		keys:         keys,
		counterRead:  counterRead,
		wsHub:        wsHub,
		logger:       logger,
		bootstrapKey: os.Getenv("API_KEY"),
		webDir:       os.Getenv("OTA_WEB_DIR"),
		runtime:      runtime,
		keyUseSeen:   make(map[uuid.UUID]time.Time),
		instance:     instance,
		identity:     identity,
		signIns:      newSignInLimiter(),
	}
	a.web = newWebFiles(a.webDir)
	a.registerMetrics()
	return a, nil
}

// SetThrottle lets a changed campaign throttle apply at once.
func (a *API) SetThrottle(t *pipeline.Throttle) { a.throttle = t }

// SetSendWindows lets a changed send window apply at once.
func (a *API) SetSendWindows(w *pipeline.SendWindows) { a.windows = w }

// SetCounterEvicter lets a counter resync drop the card's counters cached by
// the executor.
func (a *API) SetCounterEvicter(c CounterEvicter) { a.counters = c }

// SetMetrics serves h at /metrics (Prometheus text, no sign-in).
func (a *API) SetMetrics(h http.Handler) { a.metrics = h }

// SetChannelStats injects a ChannelStats provider (typically the pipeline Bus)
// so the debug endpoint can report channel depths.
func (a *API) SetChannelStats(cs ChannelStats) {
	a.channelStats = cs
}

// SetWaitingForPhone lets the campaign page show how many cards the SMSC keeps
// an SMS for because the phone could not be reached.
func (a *API) SetWaitingForPhone(f func() map[string]int) { a.waitingForPhone = f }

// SetWork lets the debug pages show the cards the engine has in memory.
func (a *API) SetWork(w CardWork) { a.work = w }

// slowChanges lets a request that changes something take longer than the
// server's WriteTimeout: to create, start or abort a campaign of millions of
// cards takes minutes, and the answer has to say whether it worked.
func slowChanges(c *gin.Context) {
	if c.Request.Method != http.MethodGet {
		if err := http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(30 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			_ = c.Error(err)
		}
	}
	c.Next()
}

// SetupRouter returns the engine's HTTP handler: /api/v1, /ws, /healthz,
// /config.json, /.well-known/idnteq.json, /metrics, /debug/pprof and the
// static console.
func (a *API) SetupRouter() *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), otelgin.Middleware("ota-api"))
	r.MaxMultipartMemory = 10 << 20
	r.RedirectTrailingSlash = false
	r.RedirectFixedPath = false

	// The console is served from the same origin; CORS only for extra origins.
	if origins := allowedOrigins(); len(origins) > 0 {
		r.Use(cors.New(cors.Config{
			AllowOrigins: origins,
			AllowMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowHeaders: []string{"Origin", "Content-Type", "Accept", "Authorization"},
			MaxAge:       12 * time.Hour,
		}))
	}

	r.GET("/healthz", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	r.GET("/config.json", a.getRuntimeConfig)
	r.GET(integration.ManifestPath, a.getManifest)
	if a.metrics != nil {
		r.GET("/metrics", gin.WrapH(a.metrics))
	}

	read, operate, keys, admin := a.require(permRead), a.require(permOperate), a.require(permKeys), a.require(permAdmin)
	cardWrite := a.requireAny(permOperate, permKeys)

	auth := r.Group("/api/v1/auth", a.auditTrail)
	{
		auth.GET("/status", a.getAuthStatus)
		auth.POST("/sign-in", a.signIn)
		auth.POST("/setup", a.setupFirstAdmin)
	}

	v1 := r.Group("/api/v1", a.auditTrail, a.authenticate, slowChanges)
	{
		v1.GET("/me", read, a.getMe)
		v1.POST("/me/password", read, a.changeOwnPassword)
		v1.POST("/auth/sign-out", read, a.signOut)
		v1.GET("/keys", admin, a.listKeys)
		v1.POST("/keys", admin, a.createKey)
		v1.DELETE("/keys/:id", admin, a.revokeKey)
		v1.GET("/users", admin, a.listUsers)
		v1.POST("/users", admin, a.createUser)
		v1.PUT("/users/:id", admin, a.updateUser)
		v1.GET("/audit", admin, a.listAudit)
		v1.GET("/audit/export", admin, a.exportAudit)

		v1.GET("/profiles", read, a.listProfiles)
		v1.POST("/profiles", admin, a.createProfile)
		v1.GET("/profiles/:id", read, a.getProfile)
		v1.PUT("/profiles/:id", admin, a.updateProfile)
		v1.DELETE("/profiles/:id", admin, a.deleteProfile)
		v1.POST("/profiles/:id/applications", admin, a.createApplication)
		v1.PUT("/profiles/:id/applications/:appId", admin, a.updateApplication)
		v1.DELETE("/profiles/:id/applications/:appId", admin, a.deleteApplication)
		v1.GET("/presets", read, a.listPresets)

		// Card writes that carry keys need the keys permission (checked in
		// the handlers); the CSV import always carries keys.
		v1.GET("/cards", read, a.listCards)
		v1.POST("/cards", cardWrite, a.createCard)
		v1.POST("/cards/import", keys, a.importCards)
		v1.GET("/cards/export", read, a.exportCards)
		v1.GET("/cards/:id", read, a.getCard)
		v1.PUT("/cards/:id", cardWrite, a.updateCard)
		v1.DELETE("/cards/:id", operate, a.deleteCard)
		v1.GET("/cards/:id/counters", read, a.getCardCounters)
		v1.PUT("/cards/:id/counters/:appId", operate, a.resyncCardCounter)
		v1.GET("/cards/:id/keys", read, a.getCardKeys)
		v1.GET("/cards/:id/scp81", read, a.getCardSCP81)
		v1.PUT("/cards/:id/scp81", keys, a.putCardSCP81)
		v1.POST("/cards/:id/scp81/check-psk", keys, a.checkCardPSK)
		v1.POST("/cards/:id/check-keys", keys, a.checkCardKeys)
		v1.PUT("/card-groups/:id/scp81-endpoint", operate, a.putGroupSCP81Endpoint)
		v1.DELETE("/card-groups/:id/scp81-endpoint", operate, a.deleteGroupSCP81Endpoint)
		v1.GET("/scp81", read, a.getSCP81)
		v1.GET("/scp81/sessions", read, a.listSCP81Sessions)
		v1.GET("/key-imports", keys, a.listKeyImports)
		v1.POST("/key-imports", keys, a.importKeys)
		v1.POST("/key-imports/file", keys, a.importKeyFile)
		v1.GET("/keystore", keys, a.getKeystoreStatus)
		v1.GET("/cards/:id/messages", read, a.listCardMessages)

		v1.GET("/card-groups", read, a.listCardGroups)
		v1.POST("/card-groups", operate, a.createCardGroup)
		v1.GET("/card-groups/:id", read, a.getCardGroup)
		v1.PUT("/card-groups/:id", operate, a.updateCardGroup)
		v1.DELETE("/card-groups/:id", operate, a.deleteCardGroup)
		v1.POST("/card-groups/:id/members", operate, a.addCardGroupMembers)
		v1.DELETE("/card-groups/:id/members", operate, a.removeCardGroupMembers)

		v1.GET("/files", read, a.listFiles)
		v1.GET("/templates", read, a.listTemplates)
		v1.POST("/templates/:id/build", operate, a.buildTemplate)

		v1.GET("/campaigns", read, a.listCampaigns)
		v1.POST("/campaigns", operate, a.createCampaign)
		v1.GET("/campaigns/:id", read, a.getCampaign)
		v1.GET("/campaigns/:id/cards", read, a.listCampaignCards)
		v1.POST("/campaigns/:id/start", operate, a.campaignAction(a.campaign.StartCampaign))
		v1.POST("/campaigns/:id/pause", operate, a.campaignAction(a.campaign.PauseCampaign))
		v1.POST("/campaigns/:id/resume", operate, a.campaignAction(a.campaign.ResumeCampaign))
		v1.POST("/campaigns/:id/abort", operate, a.campaignAction(a.campaign.AbortCampaign))
		v1.POST("/campaigns/:id/retry-failed", operate, a.campaignAction(a.campaign.RetryFailed))
		v1.PUT("/campaigns/:id/throttle", operate, a.setCampaignThrottle)
		v1.PUT("/campaigns/:id/schedule", operate, a.setCampaignSchedule)
		v1.PUT("/campaigns/:id/send-window", operate, a.setCampaignSendWindow)
		v1.POST("/campaigns/:id/approve", operate, a.approveCampaign)
		v1.POST("/key-rotations", keys, a.createKeyRotation)
		v1.GET("/campaigns/:id/results.csv", read, a.exportCampaignResults)
		v1.GET("/smsc/link", read, a.getSMSCLink)
		v1.PUT("/smsc/link", operate, a.setSMSCLink)
		v1.PUT("/smsc/rate-cap", admin, a.setSMSCRateCap)

		v1.GET("/caps", read, a.listCAPFiles)
		v1.POST("/caps/upload", operate, a.uploadCAPFile)
		v1.GET("/caps/:id", read, a.getCAPFile)
		v1.DELETE("/caps/:id", operate, a.deleteCAPFile)
		v1.GET("/caps/:id/apdu-preview", read, a.previewCAPAPDUs)

		v1.GET("/scripts", read, a.listScripts)
		v1.POST("/scripts", operate, a.createScript)
		v1.GET("/scripts/:id", read, a.getScript)
		v1.GET("/scripts/:id/versions", read, a.listScriptVersions)
		v1.PUT("/scripts/:id", operate, a.updateScript)
		v1.DELETE("/scripts/:id", operate, a.deleteScript)

		v1.GET("/dashboard/kpis", read, a.getDashboardKPIs)
		v1.GET("/dashboard/activity", read, a.getRecentActivity)
		v1.GET("/dashboard/sms-throughput", read, a.getSMSThroughput)

		v1.GET("/monitoring/health", read, a.getSystemHealth)
		v1.GET("/monitoring/messages", read, a.listMessages)
		v1.GET("/monitoring/messages/:id", read, a.getMessage)
		v1.GET("/monitoring/errors", read, a.getErrorSummary)

		v1.GET("/settings", read, a.getSettings)
		v1.PUT("/settings", admin, a.putSettings)

		a.registerGlobeRoutes(v1, read, operate, admin)
		a.registerDerivationRoutes(v1, admin)

		v1.GET("/debug/card/:id", admin, a.getDebugCard)
		v1.GET("/debug/campaign/:id", admin, a.getDebugCampaign)
		v1.GET("/debug/queues", admin, a.getDebugQueues)
		v1.GET("/debug/stuck", admin, a.getDebugStuck)
	}

	dbg := r.Group("/debug/pprof", a.authenticate, admin)
	{
		dbg.GET("/", gin.WrapF(pprof.Index))
		dbg.GET("/cmdline", gin.WrapF(pprof.Cmdline))
		dbg.GET("/profile", gin.WrapF(pprof.Profile))
		dbg.POST("/symbol", gin.WrapF(pprof.Symbol))
		dbg.GET("/symbol", gin.WrapF(pprof.Symbol))
		dbg.GET("/trace", gin.WrapF(pprof.Trace))
		dbg.GET("/:name", func(c *gin.Context) { pprof.Handler(c.Param("name")).ServeHTTP(c.Writer, c.Request) })
	}

	r.GET("/ws", a.authenticate, read, func(c *gin.Context) {
		a.wsHub.HandleWebSocket(c.Writer, c.Request)
	})

	r.NoRoute(a.serveConsole)
	return r
}

func allowedOrigins() []string {
	var out []string
	for _, o := range strings.Split(os.Getenv("ALLOWED_ORIGINS"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// ---- errors ----

// apiError is an error with the HTTP status and the text for a person.
type apiError struct {
	Status int
	Msg    string
}

func (e *apiError) Error() string { return e.Msg }

func newError(status int, format string, args ...any) error {
	return &apiError{Status: status, Msg: fmt.Sprintf(format, args...)}
}

func errBadRequest(format string, args ...any) error {
	return newError(http.StatusBadRequest, format, args...)
}
func errNotFound(format string, args ...any) error {
	return newError(http.StatusNotFound, format, args...)
}
func errConflict(format string, args ...any) error {
	return newError(http.StatusConflict, format, args...)
}
func errInvalid(format string, args ...any) error {
	return newError(http.StatusUnprocessableEntity, format, args...)
}

func errorResponse(c *gin.Context, status int, message string) {
	c.Set("ota.error", message) // for the audit trail
	c.AbortWithStatusJSON(status, gin.H{"error": message})
}

// fail writes err: an apiError with its status, anything else as a 500
// (logged, with a generic text).
func (a *API) fail(c *gin.Context, err error) {
	var ae *apiError
	if errors.As(err, &ae) {
		errorResponse(c, ae.Status, ae.Msg)
		return
	}
	a.logger.Error("request failed", zap.String("method", c.Request.Method), zap.String("path", c.FullPath()), zap.Error(err))
	errorResponse(c, http.StatusInternalServerError, "The engine could not complete the request. See the engine log for details.")
}

// pgError returns the Postgres error inside err, or nil.
func pgError(err error) *pgconn.PgError {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

func isUniqueViolation(err error, constraint string) bool {
	pe := pgError(err)
	return pe != nil && pe.Code == "23505" && (constraint == "" || pe.ConstraintName == constraint)
}

func isForeignKeyViolation(err error) bool {
	pe := pgError(err)
	return pe != nil && pe.Code == "23503"
}

// ---- responses ----

func single(c *gin.Context, status int, data any) {
	c.JSON(status, gin.H{"data": data})
}

type pageParams struct {
	Page, Size int
}

func (p pageParams) offset() int { return (p.Page - 1) * p.Size }

// paging reads page (≥ 1) and page_size (1–100, default 20).
func paging(c *gin.Context) (pageParams, error) {
	p := pageParams{Page: 1, Size: 20}
	if v := c.Query("page"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return p, errBadRequest("page must be a positive number.")
		}
		p.Page = n
	}
	if v := c.Query("page_size"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			return p, errBadRequest("page_size must be between 1 and 100.")
		}
		p.Size = n
	}
	return p, nil
}

func listResponse(c *gin.Context, data any, total int64, p pageParams) {
	pages := int((total + int64(p.Size) - 1) / int64(p.Size))
	if pages < 1 {
		pages = 1
	}
	c.JSON(http.StatusOK, gin.H{
		"data":        data,
		"total":       total,
		"page":        p.Page,
		"page_size":   p.Size,
		"total_pages": pages,
	})
}

// ---- request helpers ----

func pathUUID(c *gin.Context, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil {
		return uuid.Nil, errBadRequest("%s is not a valid ID.", name)
	}
	return id, nil
}

func queryUUID(c *gin.Context, name string) (*uuid.UUID, error) {
	v := c.Query(name)
	if v == "" {
		return nil, nil
	}
	id, err := uuid.Parse(v)
	if err != nil {
		return nil, errBadRequest("%s is not a valid ID.", name)
	}
	return &id, nil
}

// bindJSON decodes the body into dst; malformed JSON is a 400.
func bindJSON(c *gin.Context, dst any) error {
	dec := json.NewDecoder(c.Request.Body)
	if err := dec.Decode(dst); err != nil {
		return errBadRequest("The request body is not valid JSON for this call: %v", err)
	}
	return nil
}

// parseHex decodes hex in either case, ignoring spaces.
func parseHex(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, s)
	if len(s)%2 != 0 {
		return nil, fmt.Errorf("odd number of hex digits")
	}
	return hex.DecodeString(s)
}

func lowerHex(b []byte) string { return hex.EncodeToString(b) }

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (a *API) registerMetrics() {
	meter := otel.Meter("ota-api")
	_, err := meter.Int64ObservableGauge(
		"ota.campaigns.active",
		metric.WithDescription("Number of running campaigns"),
		metric.WithInt64Callback(func(ctx context.Context, observer metric.Int64Observer) error {
			var count int64
			if err := a.db.WithContext(ctx).Model(&db.Campaign{}).Where("status = ?", "running").Count(&count).Error; err != nil {
				return err
			}
			observer.Observe(count)
			return nil
		}),
	)
	if err != nil {
		a.logger.Warn("register ota-api metrics", zap.Error(err))
	}
}
