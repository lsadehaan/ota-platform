package otamanager

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"gorm.io/gorm"
)

// API holds dependencies for all HTTP handlers.
type API struct {
	db       *gorm.DB
	campaign *CampaignService
	wsHub    *WSHub
	logger   *zap.Logger
}

// NewAPI creates a new API instance.
func NewAPI(database *gorm.DB, campaignSvc *CampaignService, wsHub *WSHub, logger *zap.Logger) *API {
	return &API{
		db:       database,
		campaign: campaignSvc,
		wsHub:    wsHub,
		logger:   logger,
	}
}

// apiKeyAuth returns middleware that validates Bearer token against API_KEY env var.
// If API_KEY is unset, auth is skipped (dev mode).
func apiKeyAuth(logger *zap.Logger) gin.HandlerFunc {
	apiKey := os.Getenv("API_KEY")
	return func(c *gin.Context) {
		if apiKey == "" {
			c.Next()
			return
		}
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Bearer ") || strings.TrimPrefix(auth, "Bearer ") != apiKey {
			logger.Warn("unauthorized API request",
				zap.String("remote_addr", c.ClientIP()),
				zap.String("path", c.Request.URL.Path),
			)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
			return
		}
		c.Next()
	}
}

// SetupRouter creates and configures the Gin router with all routes.
func (a *API) SetupRouter() *gin.Engine {
	r := gin.Default()

	r.MaxMultipartMemory = 10 << 20 // 10 MB

	r.Use(cors.New(cors.Config{
		AllowOrigins:     []string{"http://localhost:3000"},
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "PATCH", "OPTIONS"},
		AllowHeaders:     []string{"Origin", "Content-Type", "Accept", "Authorization"},
		AllowCredentials: true,
		MaxAge:           12 * time.Hour,
	}))

	v1 := r.Group("/api/v1")
	v1.Use(apiKeyAuth(a.logger))
	{
		// Profiles
		v1.GET("/profiles", a.ListProfiles)
		v1.POST("/profiles", a.CreateProfile)
		v1.GET("/profiles/:id", a.GetProfile)
		v1.PUT("/profiles/:id", a.UpdateProfile)
		v1.DELETE("/profiles/:id", a.DeleteProfile)
		v1.POST("/profiles/:id/applications", a.CreateApplication)
		v1.PUT("/profiles/:id/applications/:appId", a.UpdateApplication)
		v1.DELETE("/profiles/:id/applications/:appId", a.DeleteApplication)

		// Cards
		v1.GET("/cards", a.ListCards)
		v1.POST("/cards", a.CreateCard)
		v1.GET("/cards/:id", a.GetCard)
		v1.PUT("/cards/:id", a.UpdateCard)
		v1.DELETE("/cards/:id", a.DeleteCard)
		v1.GET("/cards/:id/counters", a.GetCardCounters)
		v1.POST("/cards/import", a.ImportCards)
		v1.GET("/cards/export", a.ExportCards)

		// Card Groups
		v1.GET("/card-groups", a.ListCardGroups)
		v1.POST("/card-groups", a.CreateCardGroup)
		v1.GET("/card-groups/:id", a.GetCardGroup)
		v1.PUT("/card-groups/:id", a.UpdateCardGroup)
		v1.DELETE("/card-groups/:id", a.DeleteCardGroup)
		v1.POST("/card-groups/:id/members", a.AddCardGroupMembers)
		v1.DELETE("/card-groups/:id/members", a.RemoveCardGroupMembers)

		// Campaigns
		v1.GET("/campaigns", a.ListCampaigns)
		v1.POST("/campaigns", a.CreateCampaign)
		v1.GET("/campaigns/:id", a.GetCampaign)
		v1.POST("/campaigns/:id/start", a.StartCampaign)
		v1.POST("/campaigns/:id/pause", a.PauseCampaign)
		v1.POST("/campaigns/:id/resume", a.ResumeCampaign)
		v1.POST("/campaigns/:id/abort", a.AbortCampaign)
		v1.POST("/campaigns/:id/retry-failed", a.RetryFailedCards)

		// CAP Files
		v1.GET("/caps", a.ListCAPFiles)
		v1.POST("/caps/upload", a.UploadCAPFile)
		v1.GET("/caps/:id", a.GetCAPFile)
		v1.DELETE("/caps/:id", a.DeleteCAPFile)
		v1.GET("/caps/:id/apdu-preview", a.PreviewCAPAPDUs)

		// Scripts
		v1.GET("/scripts", a.ListScripts)
		v1.POST("/scripts", a.CreateScript)
		v1.GET("/scripts/:id", a.GetScript)
		v1.PUT("/scripts/:id", a.UpdateScript)
		v1.DELETE("/scripts/:id", a.DeleteScript)

		// Dashboard
		v1.GET("/dashboard/kpis", a.GetDashboardKPIs)
		v1.GET("/dashboard/activity", a.GetRecentActivity)
		v1.GET("/dashboard/sms-throughput", a.GetSMSThroughput)

		// Monitoring
		v1.GET("/monitoring/health", a.GetSystemHealth)
		v1.GET("/monitoring/messages", a.ListMessages)
		v1.GET("/monitoring/messages/:id", a.GetMessage)
		v1.GET("/monitoring/errors", a.GetErrorSummary)

		// Settings
		v1.GET("/settings", a.GetSettings)
		v1.PUT("/settings", a.UpdateSettings)
	}

	// WebSocket
	r.GET("/ws", func(c *gin.Context) {
		a.wsHub.HandleWebSocket(c.Writer, c.Request)
	})

	return r
}

// paginationParams extracts page/per_page from query with defaults.
func paginationParams(c *gin.Context) (page int, perPage int, offset int) {
	page = 1
	perPage = 20

	if v := c.Query("page"); v != "" {
		if p := parseInt(v); p > 0 {
			page = p
		}
	}
	if v := c.Query("page_size"); v != "" {
		if p := parseInt(v); p > 0 && p <= 100 {
			perPage = p
		}
	}
	// Also support per_page as alias
	if v := c.Query("per_page"); v != "" {
		if p := parseInt(v); p > 0 && p <= 100 {
			perPage = p
		}
	}
	offset = (page - 1) * perPage
	return
}

// parseInt is a simple int parser that returns 0 on error.
func parseInt(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// errorResponse sends a JSON error response.
func errorResponse(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{"error": message})
}

// paginatedResponse sends a JSON response with pagination metadata.
func paginatedResponse(c *gin.Context, status int, data interface{}, total int64, page, pageSize int) {
	totalPages := int(total) / pageSize
	if int(total)%pageSize != 0 {
		totalPages++
	}
	c.JSON(status, gin.H{
		"data":        data,
		"total":       total,
		"page":        page,
		"page_size":   pageSize,
		"total_pages": totalPages,
	})
}

// parseUUID parses and validates a UUID from a Gin context parameter.
func parseUUID(c *gin.Context, param string) (string, bool) {
	id := c.Param(param)
	if len(id) != 36 {
		errorResponse(c, http.StatusBadRequest, "invalid UUID: "+param)
		return "", false
	}
	return id, true
}
