package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/app/publishing"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/ai"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// Server coordinates the HTTP router, binding Bounded Context handlers (Publishing, Channel, Media, AI, System)
// and Platform Adapters (Facebook OAuth/Webhooks).
type Server struct {
	cfg       *config.Config
	store     database.Store
	redis     *redis.Client
	cipher    *crypto.TokenCipher
	creds     *credentials.Service
	registry  *domain.PublisherRegistry
	fbClient  *facebook.Client
	s3        *storage.S3Service
	aiGen     *ai.GeminiGenerator
	notifier  *notifier.TelegramNotifier
	processor *worker.Processor
	logger    *slog.Logger

	publishing *publishing.Service
	oauthApp   func(domain.PlatformType) (config.OAuthAppConfig, bool) // cfg.OAuthApp; tests add a platform
}

func NewServer(
	cfg *config.Config,
	store database.Store,
	redisClient *redis.Client,
	cipher *crypto.TokenCipher,
	creds *credentials.Service,
	registry *domain.PublisherRegistry,
	fbClient *facebook.Client, // Facebook sign-in, linking and manual Page tokens; everything else uses the registry
	s3 *storage.S3Service,
	aiGen *ai.GeminiGenerator,
	notif *notifier.TelegramNotifier,
	proc *worker.Processor,
	logger *slog.Logger,
) *Server {
	if registry == nil {
		panic("api.NewServer: nil publisher registry")
	}
	s := &Server{
		cfg:       cfg,
		store:     store,
		redis:     redisClient,
		cipher:    cipher,
		creds:     creds,
		registry:  registry,
		fbClient:  fbClient,
		s3:        s3,
		aiGen:     aiGen,
		notifier:  notif,
		processor: proc,
		logger:    logger,
		oauthApp:  cfg.OAuthApp,
	}
	s.publishing = publishing.NewService(store, redisClient, s, registry, logger)
	return s
}

// Handler initializes the HTTP router with modules structured by Bounded Contexts.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 1. System & Observability Module (system_handler.go & ui_dashboard.go)
	mux.HandleFunc("GET /", s.handleDashboardUI)
	mux.HandleFunc("GET /healthz", s.handleHealthCheck)
	mux.HandleFunc("GET /api/v1/stats", s.handleGetStats)
	mux.HandleFunc("GET /api/v1/platforms", s.handleListPlatforms)

	// 2. Multi-Tenant Identity & RBAC Module (org_handler.go)
	mux.HandleFunc("POST /api/v1/auth/register", s.handleAuthRegister)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleAuthLogin)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleAuthMe)
	mux.HandleFunc("POST /api/v1/auth/claim-legacy-workspace", s.handleClaimLegacyWorkspace)
	mux.HandleFunc("DELETE /api/v1/auth/connector-tokens", s.handleRevokeConnectorTokens)
	mux.HandleFunc("GET /api/v1/organizations", s.handleListOrganizations)
	mux.HandleFunc("POST /api/v1/organizations", s.handleCreateOrganization)
	mux.HandleFunc("GET /api/v1/organizations/{id}/members", s.handleListOrganizationMembers)
	mux.HandleFunc("POST /api/v1/organizations/{id}/members", s.orgAdmin(s.handleAddOrganizationMember))
	mux.HandleFunc("DELETE /api/v1/organizations/{id}/members/{memberId}", s.orgAdmin(s.handleRemoveOrganizationMember))
	mux.HandleFunc("POST /api/v1/invitations/accept", s.handleAcceptInvitation)
	mux.HandleFunc("GET /api/v1/audit-logs", s.orgAdmin(s.handleListAuditLogs))

	// 3. Channel Groups & RBAC Module (channel_group_handler.go)
	mux.HandleFunc("GET /api/v1/channel-groups", s.handleListChannelGroups)
	mux.HandleFunc("POST /api/v1/channel-groups", s.orgAdmin(s.handleCreateChannelGroup))
	mux.HandleFunc("DELETE /api/v1/channel-groups/{id}", s.orgAdmin(s.handleDeleteChannelGroup))
	mux.HandleFunc("PUT /api/v1/channel-groups/{id}/channels", s.orgAdmin(s.handleSetChannelGroupChannels))
	mux.HandleFunc("GET /api/v1/channel-groups/{id}/permissions", s.orgAdmin(s.handleListChannelGroupPermissions))
	mux.HandleFunc("POST /api/v1/channel-groups/{id}/permissions", s.orgAdmin(s.handleSetChannelGroupPermission))
	mux.HandleFunc("DELETE /api/v1/channel-groups/{id}/permissions/{memberId}", s.orgAdmin(s.handleDeleteChannelGroupPermission))

	// 4. Post & Publishing Core Domain Module (publishing_handler.go)
	mux.HandleFunc("GET /api/v1/posts", s.handleListPosts)
	mux.HandleFunc("POST /api/v1/posts", s.handleCreatePost)
	mux.HandleFunc("POST /api/v1/posts/bulk", s.handleBulkCreatePosts)
	mux.HandleFunc("POST /api/v1/posts/bulk/preview", s.handleBulkPreviewPosts)
	mux.HandleFunc("GET /api/v1/posts/batches/{id}", s.handleGetPostBatch)
	mux.HandleFunc("GET /api/v1/posts/{id}", s.handleGetPostDetail)
	mux.HandleFunc("PATCH /api/v1/posts/{id}", s.handleUpdatePost)
	mux.HandleFunc("POST /api/v1/posts/{id}/publish-now", s.handlePublishPostNow)
	mux.HandleFunc("POST /api/v1/posts/{id}/comments/retry", s.handleRetryPostComments)
	mux.HandleFunc("POST /api/v1/posts/{id}/cancel", s.handleCancelPost)
	mux.HandleFunc("POST /api/v1/posts/{id}/unschedule", s.handleUnschedulePost)
	mux.HandleFunc("POST /api/v1/posts/{id}/submit-approval", s.handlePostSubmitApproval)
	mux.HandleFunc("POST /api/v1/posts/{id}/review", s.handleReviewPost)

	// 4b. Content Library Module: reusable ready-made posts + schedule-from-library (library_handler.go)
	mux.HandleFunc("GET /api/v1/library", s.handleListLibrary)
	mux.HandleFunc("POST /api/v1/library", s.handleCreateLibraryItem)
	mux.HandleFunc("GET /api/v1/library/{id}", s.handleGetLibraryItem)
	mux.HandleFunc("PATCH /api/v1/library/{id}", s.handleUpdateLibraryItem)
	mux.HandleFunc("DELETE /api/v1/library/{id}", s.handleDeleteLibraryItem)
	mux.HandleFunc("POST /api/v1/library/{id}/restore", s.handleRestoreLibraryItem)
	mux.HandleFunc("POST /api/v1/library/{id}/schedule", s.handleScheduleLibraryItem)

	// 5. Channel (Publishing Target) Module (channel_handler.go)
	mux.HandleFunc("GET /api/v1/channels", s.handleListChannels)
	mux.HandleFunc("GET /api/v1/connections", s.handleListConnections)
	mux.HandleFunc("POST /api/v1/channels", s.orgAdmin(s.handleUpsertChannel))
	mux.HandleFunc("DELETE /api/v1/channels/{id}", s.handleDeleteChannel)
	mux.HandleFunc("POST /api/v1/channels/{id}/verify-token", s.handleVerifyChannelToken)
	mux.HandleFunc("GET /api/v1/channels/{id}/health", s.handleGetChannelHealth)
	mux.HandleFunc("POST /api/v1/channels/{id}/health/refresh", s.handleRefreshChannelHealth)

	// 6. Media Management Module (media_handler.go)
	_ = os.MkdirAll("./uploads", 0755)
	mux.Handle("GET /uploads/", http.StripPrefix("/uploads/", http.FileServer(http.Dir("./uploads"))))
	mux.HandleFunc("POST /api/v1/media/upload", s.author(s.handleMediaUpload))
	mux.HandleFunc("POST /api/v1/media/presign", s.author(s.handlePresignUpload))
	mux.HandleFunc("POST /api/v1/media/upload-tickets", s.author(s.handleCreateUploadTicket))

	// 7. AI Content Generation Module (ai_handler.go)
	mux.HandleFunc("POST /api/v1/ai/generate", s.author(s.handleAIGenerateContent))

	// 8. Facebook Platform Adapter Module: OAuth2 & Webhooks (facebook_handler.go)
	mux.HandleFunc("GET /api/v1/auth/facebook/signin", s.handleFBSignIn)
	mux.HandleFunc("GET /api/v1/auth/facebook/link", s.handleFBLink)
	mux.HandleFunc("DELETE /api/v1/auth/facebook/link", s.handleFBUnlink)
	mux.HandleFunc("GET /api/v1/auth/{platform}/login", s.orgAdmin(s.handleConnectLogin))
	mux.HandleFunc("GET /api/v1/auth/{platform}/callback", s.handleConnectCallback)
	mux.HandleFunc("POST /api/v1/auth/facebook/exchange-token", s.orgAdmin(s.handleFBExchangeUserToken))
	mux.HandleFunc("GET /api/v1/webhooks/facebook", s.handleFBWebhookVerify)
	mux.HandleFunc("POST /api/v1/webhooks/facebook", s.handleFBWebhookEvent)

	api := s.tenantMiddleware(mux)
	if s.cfg.PublicAPIURL == "" {
		return s.withMiddlewares(api)
	}
	// Remote MCP connector + its OAuth server (mcp_handler.go, oauth_handler.go). These routes do
	// their own authentication; tool calls re-enter the API handler in-process.
	conn := newConnector(s, s.withMiddlewares(api))
	return s.withMiddlewares(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := conn.route(r); h != nil {
			h(w, r)
			return
		}
		api.ServeHTTP(w, r)
	}))
}

func (s *Server) withMiddlewares(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-Admin-Key, X-Organization-Id, MCP-Protocol-Version, Mcp-Session-Id")
		w.Header().Set("Access-Control-Expose-Headers", "WWW-Authenticate")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("Recovered from HTTP panic", "panic", rec, "path", r.URL.Path)
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error": "internal server error",
				})
			}
		}()

		next.ServeHTTP(w, r)

		s.logger.Info("HTTP request",
			"method", r.Method,
			"path", r.URL.Path,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
