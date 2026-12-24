package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/publishing"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

func testRegistry(t *testing.T, fbClient *facebook.Client) *domain.PublisherRegistry {
	t.Helper()
	registry, err := platform.NewRegistry(platform.Deps{Facebook: fbClient})
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

// videoPlatform is a registered platform that is not Facebook: video only, no comments.
type videoPlatform struct{}

func (videoPlatform) Platform() domain.PlatformType { return "TESTPLAT" }
func (videoPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "TESTPLAT", DisplayName: "TestPlat", AccountNoun: "Studio", MediaTypes: []string{domain.MediaTypeVideo}}
}
func (videoPlatform) Publish(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
	return &domain.PublishResult{}, nil
}
func (videoPlatform) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return &domain.TokenHealthResult{IsValid: true}, nil
}

type countingTransport struct {
	next  http.RoundTripper
	calls int
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls++
	return c.next.RoundTrip(r)
}

// setupPlatformServer rebuilds the test server through NewServer with Facebook and TESTPLAT registered.
func setupPlatformServer(t *testing.T) (*Server, http.Handler, *countingTransport) {
	t.Helper()
	base, _, store := setupTestServer(t)
	graph := &countingTransport{next: testGraphTransport{}}
	fb := facebook.NewClient(base.cfg.FBGraphBaseURL, base.cfg.FBGraphVersion).WithHTTPClient(&http.Client{Transport: graph})
	registry, err := domain.NewPublisherRegistry(facebook.NewPublisherAdapter(fb), videoPlatform{})
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(base.cfg, store, base.redis, base.cipher, testCreds(store, base.cipher, registry), registry, fb, base.s3, base.aiGen, base.notifier, base.processor, base.logger)
	return s, s.Handler(), graph
}

func callAPI(t *testing.T, s *Server, h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	serveTest(t, s, h, rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func wantBody(t *testing.T, rec *httptest.ResponseRecorder, status int, body string) {
	t.Helper()
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Fatalf("want %d %s\n got %d %s", status, body, rec.Code, rec.Body.String())
	}
}

func TestManualChannelOnlyForRegisteredFacebook(t *testing.T) {
	s, h, graph := setupPlatformServer(t)
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	body := func(platform string) string {
		return `{"platform":"` + platform + `","external_id":"100200300","name":"P","access_token":"EAABsbCS1iHgBO1234567890"}`
	}
	wantBody(t, callAPI(t, s, h, "POST", "/api/v1/channels", body("tiktok")), 400, `{"error":"platform TIKTOK is not supported"}`)
	wantBody(t, callAPI(t, s, h, "POST", "/api/v1/channels", body("TESTPLAT")), 400, `{"error":"manual token connection is only available for FACEBOOK"}`)
	wantBody(t, callAPI(t, s, h, "POST", "/api/v1/channels", `{"platform":"TESTPLAT"}`), 400, `{"error":"manual token connection is only available for FACEBOOK"}`)
	wantBody(t, callAPI(t, s, h, "POST", "/api/v1/channels", `{}`), 400, `{"error":"external_id, name, and access_token are required"}`)
	if channels, _ := s.store.ListChannels(ctx); len(channels) != 0 || graph.calls != 0 {
		t.Fatalf("a refused platform must store nothing and call no provider: channels=%d calls=%d", len(channels), graph.calls)
	}
	for _, platform := range []string{"", "facebook"} {
		if rec := callAPI(t, s, h, "POST", "/api/v1/channels", body(platform)); rec.Code != 201 || !strings.Contains(rec.Body.String(), `"platform":"FACEBOOK"`) {
			t.Fatalf("platform %q must connect as FACEBOOK, got %d %s", platform, rec.Code, rec.Body.String())
		}
	}
	if channels, _ := s.store.ListChannels(ctx); len(channels) != 1 || channels[0].HasRefreshToken() || channels[0].TokenExpiresAt != nil || channels[0].RefreshTokenExpiresAt != nil {
		t.Fatalf("a manual token has no refresh token and no expiry: %+v", channels)
	}
}

func TestBulkEndpointsRejectAnUnsupportedMediaType(t *testing.T) {
	s, h, _ := setupPlatformServer(t)
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	ch, err := s.store.UpsertChannel(ctx, &domain.Channel{Platform: "TESTPLAT", ExternalID: "v", Name: "clips", EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"channel_id":"` + ch.ID + `","items":[{"content":"hi","scheduled_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}]}`
	for _, path := range []string{"/api/v1/posts/bulk/preview", "/api/v1/posts/bulk"} {
		wantBody(t, callAPI(t, s, h, "POST", path, body), 400, `{"error":"items[0]: TestPlat does not support media_type NONE (channel clips)"}`)
	}
	if posts, _ := s.store.QueryPosts(ctx, domain.PostQuery{}); len(posts) != 0 {
		t.Fatalf("nothing may be written, got %d posts", len(posts))
	}
}

func TestListPlatforms(t *testing.T) {
	s, h, _ := setupTestServer(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/platforms", nil))
	if rec.Code != 401 {
		t.Fatalf("anonymous must be 401, got %d", rec.Code)
	}
	req := httptest.NewRequest("GET", "/api/v1/platforms", nil)
	authenticateTestRole(t, s, req, "MEMBER", "")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	wantBody(t, rec, 200, `{"platforms":[{"platform":"FACEBOOK","display_name":"Facebook","account_noun":"Page","media_types":["NONE","LINK","IMAGE","ALBUM","VIDEO","REEL"],"comments":true}]}`)
}

func TestNewServerRefusesANilRegistry(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("want a panic")
		}
	}()
	NewServer(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
}

var _ publishing.PlatformCatalog = (*domain.PublisherRegistry)(nil)
