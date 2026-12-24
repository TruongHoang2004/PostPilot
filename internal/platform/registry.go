// Package platform wires the publishing adapters into the registry the core uses. It is the only place that
// constructs adapters; adapter packages must never import it.
package platform

import (
	"errors"
	"fmt"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// Deps are the platform API clients available to this process. A nil client leaves its platform out.
type Deps struct {
	Facebook *facebook.Client
}

// NewRegistry registers the adapter of every configured client.
func NewRegistry(d Deps) (*domain.PublisherRegistry, error) {
	var adapters []domain.PublisherPort
	if d.Facebook != nil {
		adapters = append(adapters, facebook.NewPublisherAdapter(d.Facebook))
	}
	if len(adapters) == 0 {
		return nil, errors.New("no publishing platform configured")
	}
	return domain.NewPublisherRegistry(adapters...)
}

// BuildFromConfig is the single production builder, shared by cmd/api and cmd/worker so both processes enable
// the same platforms. The Facebook client is also returned for sign-in, linking and manual Page tokens.
func BuildFromConfig(cfg *config.Config) (*domain.PublisherRegistry, *facebook.Client, error) {
	fbClient := facebook.NewClient(cfg.FBGraphBaseURL, cfg.FBGraphVersion)
	registry, err := NewRegistry(Deps{Facebook: fbClient})
	if err != nil {
		return nil, nil, err
	}
	return registry, fbClient, nil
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
