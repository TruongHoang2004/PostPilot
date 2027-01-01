package api

import (
	"net/http"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// handleHealthCheck checks health and connectivity for API Server and Redis queues.
func (s *Server) handleHealthCheck(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	redisErr := s.redis.Ping(ctx)
	dbErr := s.store.Ping(ctx)
	redisMode := "redis-tcp"
	if s.redis.IsMemoryFallback() {
		redisMode = "in-memory-fallback"
	}

	fastDepth, _ := s.redis.QueueDepth(ctx, domain.QueueTierFast)
	heavyDepth, _ := s.redis.QueueDepth(ctx, domain.QueueTierHeavy)
	uploadDepth, _ := s.redis.QueueDepth(ctx, domain.QueueTierUpload)

	status, code := "healthy", http.StatusOK
	if redisErr != nil || dbErr != nil {
		status = "unhealthy"
		code = http.StatusServiceUnavailable
	}
	storageProvider := ""
	if s.s3 != nil {
		storageProvider = s.s3.Provider
	}
	writeJSON(w, code, map[string]any{
		"storage_provider":   storageProvider,
		"storage_configured": s.s3.Configured(),
		"database_ok":        dbErr == nil,
		"status":             status,
		"service":            "postpilot-api",
		"redis_mode":         redisMode,
		"redis_ok":           redisErr == nil,
		"fast_queue_depth":   fastDepth,
		"heavy_queue_depth":  heavyDepth,
		"upload_queue_depth": uploadDepth,
		"timestamp":          time.Now().UTC(),
	})
}

// handleGetStats returns aggregated system statistics.
func (s *Server) handleGetStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	stats, err := s.store.GetSystemStats(ctx)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	stats.FastQueueDepth, _ = s.redis.QueueDepth(ctx, domain.QueueTierFast)
	stats.HeavyQueueDepth, _ = s.redis.QueueDepth(ctx, domain.QueueTierHeavy)
	stats.UploadQueueDepth, _ = s.redis.QueueDepth(ctx, domain.QueueTierUpload)

	writeJSON(w, http.StatusOK, stats)
}

// handleListPlatforms lists the platforms this server can publish to and what each supports.
func (s *Server) handleListPlatforms(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"platforms": s.registry.Platforms()})
}
