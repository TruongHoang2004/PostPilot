package worker

import (
	"io"
	"log/slog"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// testCreds is a credential service that knows no platform application, which is all Facebook needs.
func testCreds(store credentials.Store, cipher *crypto.TokenCipher, registry *domain.PublisherRegistry) *credentials.Service {
	none := func(domain.PlatformType) (domain.OAuthApp, bool) { return domain.OAuthApp{}, false }
	return credentials.New(store, cipher, registry, none, slog.New(slog.NewTextHandler(io.Discard, nil)))
}
