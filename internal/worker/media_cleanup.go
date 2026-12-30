package worker

import (
	"log/slog"

	"github.com/TruongHoang2004/PostPilot/internal/app/mediacleanup"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// NewMediaCleanerFromConfig returns the media cleaner, or nil when MEDIA_CLEANUP_ENABLED is off or
// object storage is not configured (then nothing is ever deleted).
func NewMediaCleanerFromConfig(cfg *config.Config, store database.Store, objects *storage.S3Service, fbClient *facebook.Client, logger *slog.Logger) *mediacleanup.Cleaner {
	if !cfg.MediaCleanupEnabled {
		return nil
	}
	if objects == nil || !objects.Configured() {
		logger.Warn("MEDIA_CLEANUP_ENABLED is set but object storage is not configured; media cleanup stays off")
		return nil
	}
	if fbClient == nil {
		logger.Warn("MEDIA_CLEANUP_ENABLED is set but no Facebook client exists; media cleanup stays off")
		return nil
	}
	if cfg.MediaPlaceholderURL == "" {
		logger.Warn("MEDIA_PLACEHOLDER_URL is not set: posts without a usable thumbnail keep their media")
	}
	logger.Info("Media cleanup after publishing is enabled")
	return mediacleanup.New(store, objects, fbClient, cfg.MediaPlaceholderURL, logger)
}
