package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/app/mediacleanup"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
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

// PictureSource returns a lookup of the platform's preview image of a published object. It loads the
// channel and gets its token (refreshed when due, like every other use) only when called.
func PictureSource(store database.Store, registry *domain.PublisherRegistry, creds *credentials.Service, channelID, externalPostID, mediaType string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		channel, err := store.GetChannelByID(ctx, channelID)
		if err != nil {
			return "", err
		}
		publisher, err := registry.Get(channel.Platform)
		if err != nil {
			return "", err
		}
		source, ok := publisher.(domain.PicturePort)
		if !ok {
			return "", fmt.Errorf("platform %s has no preview images", channel.Platform)
		}
		token, err := creds.AccessToken(ctx, channel)
		var corrupt *credentials.CorruptError
		if errors.As(err, &corrupt) {
			return "", errors.New("token decryption error")
		}
		if err != nil {
			return "", err
		}
		return source.PictureURL(ctx, token, externalPostID, mediaType)
	}
}

// PictureSourceForPost is PictureSource for a post id: the post is loaded only when the preview is needed.
func PictureSourceForPost(store database.Store, registry *domain.PublisherRegistry, creds *credentials.Service, postID string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		post, err := store.GetPostByID(ctx, postID)
		if err != nil {
			return "", err
		}
		return PictureSource(store, registry, creds, post.ChannelID, post.ExternalPostID, post.MediaType)(ctx)
	}
}
