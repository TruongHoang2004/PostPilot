// Package platform wires the publishing adapters into the registry the core uses. It is the only place that
// constructs adapters; adapter packages must never import it.
package platform

import (
	"errors"
	"fmt"
	"log/slog"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube"
)

// Deps are the platform API clients available to this process. A nil client leaves its platform out.
type Deps struct {
	Facebook *facebook.Client
	YouTube  *youtube.Adapter
}

// NewRegistry registers the adapter of every configured client.
func NewRegistry(d Deps) (*domain.PublisherRegistry, error) {
	var adapters []domain.PublisherPort
	if d.Facebook != nil {
		adapters = append(adapters, facebook.NewPublisherAdapter(d.Facebook))
	}
	if d.YouTube != nil {
		adapters = append(adapters, d.YouTube)
	}
	if len(adapters) == 0 {
		return nil, errors.New("no publishing platform configured")
	}
	return domain.NewPublisherRegistry(adapters...)
}

// BuildFromConfig is the single production builder, shared by cmd/api and cmd/worker so both processes enable
// the same platforms. The Facebook client is also returned for sign-in, linking and manual Page tokens.
func BuildFromConfig(cfg *config.Config, logger *slog.Logger) (*domain.PublisherRegistry, *facebook.Client, error) {
	fbClient := facebook.NewClient(cfg.FBGraphBaseURL, cfg.FBGraphVersion)
	registry, err := NewRegistry(Deps{Facebook: fbClient, YouTube: youtubeFrom(cfg, logger)})
	if err != nil {
		return nil, nil, err
	}
	return registry, fbClient, nil
}

// youtubeFrom builds the YouTube adapter if YouTube is set up. Wrong settings leave YouTube out: they must not keep the
// other platforms from publishing.
func youtubeFrom(cfg *config.Config, logger *slog.Logger) *youtube.Adapter {
	switch {
	case cfg.YouTubeClientID == "" && cfg.YouTubeClientSecret == "":
		return nil
	case cfg.YouTubeClientID == "":
		logger.Error("YouTube is left out", "missing", "YOUTUBE_CLIENT_ID")
		return nil
	case cfg.YouTubeClientSecret == "":
		logger.Error("YouTube is left out", "missing", "YOUTUBE_CLIENT_SECRET")
		return nil
	}
	adapter, err := youtube.New(youtube.Config{
		UploadsPerWorkspace: cfg.YouTubeUploadsPerWorkspace, MaxVideoBytes: int64(cfg.YouTubeMaxVideoMB) << 20,
		APIBaseURL: cfg.YouTubeAPIBaseURL, OAuthBaseURL: cfg.YouTubeOAuthBaseURL,
	})
	if err != nil {
		logger.Error("YouTube is left out", "error", err)
		return nil
	}
	return adapter
}

// OAuthApps looks up the application a platform's tokens are refreshed with.
func OAuthApps(cfg *config.Config) func(domain.PlatformType) (domain.OAuthApp, bool) {
	return func(platform domain.PlatformType) (domain.OAuthApp, bool) {
		app, ok := cfg.OAuthApp(platform)
		return app.OAuthApp, ok
	}
}

// Names renders the registered platforms for the startup log, e.g. "[FACEBOOK]".
func Names(registry *domain.PublisherRegistry) string {
	names := []domain.PlatformType{}
	for _, d := range registry.Platforms() {
		names = append(names, d.Platform)
	}
	return fmt.Sprint(names)
}
