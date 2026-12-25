package platform

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// From the names in the environment to the adapters: a wrong name, unit or default would show on the server only.

// fromEnvironment builds the platforms as the processes do. What env does not name is not set.
func fromEnvironment(t *testing.T, env map[string]string) (*config.Config, *domain.PublisherRegistry) {
	t.Helper()
	for _, name := range []string{"YOUTUBE_CLIENT_ID", "YOUTUBE_CLIENT_SECRET", "YOUTUBE_REDIRECT_URI", "YOUTUBE_UPLOADS_PER_WORKSPACE", "YOUTUBE_MAX_VIDEO_MB", "YOUTUBE_API_BASE_URL", "YOUTUBE_OAUTH_BASE_URL",
		"TIKTOK_CLIENT_KEY", "TIKTOK_CLIENT_SECRET", "TIKTOK_REDIRECT_URI", "TIKTOK_API_BASE_URL"} {
		t.Setenv(name, env[name])
	}
	cfg := config.Load()
	reg, _, err := BuildFromConfig(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return cfg, reg
}

func TestApplicationsFromTheEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want map[domain.PlatformType]domain.OAuthApp
	}{
		"complete": {map[string]string{"YOUTUBE_CLIENT_ID": " an-id ", "YOUTUBE_CLIENT_SECRET": " a-secret\n", "YOUTUBE_REDIRECT_URI": "https://postpilot.example/youtube",
			"TIKTOK_CLIENT_KEY": " a-key ", "TIKTOK_CLIENT_SECRET": " another-secret\n", "TIKTOK_REDIRECT_URI": "https://postpilot.example/tiktok"},
			map[domain.PlatformType]domain.OAuthApp{domain.PlatformYouTube: {ClientID: "an-id", ClientSecret: "a-secret", RedirectURI: "https://postpilot.example/youtube"},
				domain.PlatformTikTok: {ClientID: "a-key", ClientSecret: "another-secret", RedirectURI: "https://postpilot.example/tiktok"}}},
		"on a developer's machine": {map[string]string{"YOUTUBE_CLIENT_ID": "an-id", "YOUTUBE_CLIENT_SECRET": "a-secret", "TIKTOK_CLIENT_KEY": "a-key", "TIKTOK_CLIENT_SECRET": "another-secret"},
			map[domain.PlatformType]domain.OAuthApp{domain.PlatformYouTube: {ClientID: "an-id", ClientSecret: "a-secret", RedirectURI: "http://localhost:8080/api/v1/auth/youtube/callback"},
				domain.PlatformTikTok: {ClientID: "a-key", ClientSecret: "another-secret", RedirectURI: "http://localhost:8080/api/v1/auth/tiktok/callback"}}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, reg := fromEnvironment(t, tc.env)
			for platform, want := range tc.want {
				if app, ok := OAuthApps(cfg)(platform); !ok || app != want {
					t.Errorf("%s: %+v %v, want %+v", platform, app, ok, want)
				}
				if _, err := reg.Get(platform); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestYouTubeLimitsFromTheEnvironment(t *testing.T) {
	for name, tc := range map[string]struct {
		uploads, size string
		want          int
		refusal       string
	}{
		"set":     {"7", "3", 7, "video lớn hơn 3 MB"},
		"not set": {"", "", 20, "video lớn hơn 2048 MB"},
	} {
		t.Run(name, func(t *testing.T) {
			_, reg := fromEnvironment(t, map[string]string{"YOUTUBE_CLIENT_ID": "an-id", "YOUTUBE_CLIENT_SECRET": "a-secret", "YOUTUBE_UPLOADS_PER_WORKSPACE": tc.uploads, "YOUTUBE_MAX_VIDEO_MB": tc.size})
			tube, err := reg.Get(domain.PlatformYouTube)
			if err != nil {
				t.Fatal(err)
			}
			if share, _, _ := tube.(domain.SharedQuota).WorkspaceShare(time.Now()); share != tc.want {
				t.Errorf("a workspace has %d uploads, want %d", share, tc.want)
			}
			_, err = tube.Publish(t.Context(), domain.PublishRequest{
				Post: &domain.Post{MediaType: domain.MediaTypeVideo, MediaURLs: []string{"https://cdn.example/a.mp4"},
					PlatformOptions: domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(`{"title":"a","privacy":"private","made_for_kids":false}`)}},
				OpenMedia: func(context.Context, string, int64) (*domain.MediaStream, error) {
					return &domain.MediaStream{MediaInfo: domain.MediaInfo{Size: 1 << 50, Version: "v"}, Body: io.NopCloser(strings.NewReader(""))}, nil
				},
			})
			if e, ok := err.(domain.OperatorError); !ok || e.OperatorText() != tc.refusal {
				t.Errorf("a file larger than any limit: %v, want %q", err, tc.refusal)
			}
		})
	}
}

// A test server stands in for the platforms: each of its addresses reaches the calls it is meant for.
func TestAddressesFromTheEnvironment(t *testing.T) {
	var asked []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { asked = append(asked, r.URL.Path) }))
	defer server.Close()
	cfg, reg := fromEnvironment(t, map[string]string{"YOUTUBE_CLIENT_ID": "an-id", "YOUTUBE_CLIENT_SECRET": "a-secret", "YOUTUBE_API_BASE_URL": server.URL + "/api", "YOUTUBE_OAUTH_BASE_URL": server.URL + "/oauth",
		"TIKTOK_CLIENT_KEY": "a-key", "TIKTOK_CLIENT_SECRET": "another-secret", "TIKTOK_API_BASE_URL": server.URL + "/tiktok"})
	for platform, want := range map[domain.PlatformType][]string{
		domain.PlatformYouTube: {"/api/youtube/v3/channels", "/oauth/token"},
		domain.PlatformTikTok:  {"/tiktok/v2/user/info/", "/tiktok/v2/oauth/token/"},
	} {
		adapter, err := reg.Get(platform)
		if err != nil {
			t.Fatal(err)
		}
		app, _ := OAuthApps(cfg)(platform)
		asked = nil
		_, _ = adapter.VerifyToken(t.Context(), "a-token")
		_, _ = adapter.(domain.TokenRefresher).Refresh(t.Context(), app, "a-refresh-token")
		if len(asked) != 2 || asked[0] != want[0] || asked[1] != want[1] {
			t.Errorf("%s: asked %q, want %q", platform, asked, want)
		}
	}
}
