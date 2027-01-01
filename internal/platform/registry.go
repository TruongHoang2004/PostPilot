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
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube"
)

// Deps are the platform API clients available to this process. A nil client leaves its platform out.
type Deps struct {
	Facebook *facebook.Client
	YouTube  *youtube.Adapter
	TikTok   *tiktok.Adapter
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
	if d.TikTok != nil {
		adapters = append(adapters, d.TikTok)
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
	registry, err := NewRegistry(Deps{Facebook: fbClient, YouTube: youtubeFrom(cfg, logger), TikTok: tiktokFrom(cfg, logger)})
	if err != nil {
		return nil, nil, err
	}
	return registry, fbClient, nil
}

// offered reports whether the application of an optional platform is set up. Half of one is a mistake.
//
// Wrong settings leave their platform out: they must not keep the others from publishing.
func offered(cfg *config.Config, platform domain.PlatformType, name string, logger *slog.Logger) bool {
	app, _ := cfg.OAuthApp(platform)
	switch {
	case app.ClientID == "" && app.ClientSecret == "":
		return false
	case app.ClientID == "":
		leftOut(logger, name, "missing", app.ClientIDEnv)
		return false
	case app.ClientSecret == "":
		leftOut(logger, name, "missing", app.SecretEnv)
		return false
	}
	return true
}

func leftOut(logger *slog.Logger, name, why string, what any) {
	logger.Error(name+" is left out", why, what)
}

func youtubeFrom(cfg *config.Config, logger *slog.Logger) *youtube.Adapter {
	if !offered(cfg, domain.PlatformYouTube, "YouTube", logger) {
		return nil
	}
	adapter, err := youtube.New(youtube.Config{
		UploadsPerWorkspace: cfg.YouTubeUploadsPerWorkspace, MaxVideoBytes: int64(cfg.YouTubeMaxVideoMB) << 20,
		APIBaseURL: cfg.YouTubeAPIBaseURL, OAuthBaseURL: cfg.YouTubeOAuthBaseURL,
	})
	if err != nil {
		leftOut(logger, "YouTube", "error", err)
		return nil
	}
	return adapter
}

func tiktokFrom(cfg *config.Config, logger *slog.Logger) *tiktok.Adapter {
	if !offered(cfg, domain.PlatformTikTok, "TikTok", logger) {
		return nil
	}
	adapter, err := tiktok.New(cfg.TikTokAPIBaseURL)
	if err != nil {
		leftOut(logger, "TikTok", "error", err)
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
