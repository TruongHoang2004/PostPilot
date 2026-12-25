package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

type healthGraph struct{}

func (healthGraph) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `{"error":{"message":"unexpected","code":100}}`
	code := 400
	switch {
	case strings.HasSuffix(r.URL.Path, "/page-a"):
		body, code = `{"followers_count":1200,"fan_count":1100}`, 200
	case strings.Contains(r.URL.Path, "/page-a_"):
		body, code = `{"reactions":{"summary":{"total_count":7}},"comments":{"summary":{"total_count":1}}}`, 200
	}
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestChannelHealthReportRefreshAndTenantScope(t *testing.T) {
	srv, handler, store := setupTestServer(t)
	fb := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: healthGraph{}})
	srv.registry = testRegistry(t, fb)

	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	enc, _ := srv.cipher.Encrypt("EAAB_page_token")
	mk := func(ext, name string) *domain.Channel {
		c, err := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: ext, Name: name,
			EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := mk("page-a", "Page A"), mk("page-b", "Page B")
	at := time.Now().UTC().Add(-3 * time.Hour)
	for i, ch := range []*domain.Channel{a, b} {
		p, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeImage,
			MediaURLs: []string{"https://cdn.example/same.jpg"}, Status: domain.PostStatusScheduled, ScheduledAt: at, MaxRetries: 3})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = store.MarkPostPublished(ctx, p.ID, domain.Publication{ExternalPostID: ch.ExternalID + "_" + string(rune('1'+i)), PublishedAt: at})
	}

	if _, err := store.CreatePost(ctx, &domain.Post{ChannelID: a.ID, Content: "y", MediaType: domain.MediaTypeNone,
		Status: domain.PostStatusAwaitingPlatform, ScheduledAt: time.Now().UTC().Add(-10 * time.Minute), MaxRetries: 3}); err != nil {
		t.Fatal(err)
	}

	otherCtx := domain.WithTenantContext(t.Context(), &domain.TenantContext{OrganizationID: "11111111-2222-3333-4444-555555555555"})
	foreign, err := store.UpsertChannel(otherCtx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "page-x", Name: "Foreign",
		EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}

	call := func(method, path string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, nil)
		rec := httptest.NewRecorder()
		serveTest(t, srv, handler, rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	code, out := call("GET", "/api/v1/channels/"+a.ID+"/health?tz=Asia/Ho_Chi_Minh")
	if code != 200 {
		t.Fatalf("health: %d %v", code, out)
	}
	report := out["report"].(map[string]any)
	shared := report["shared_content"].([]any)
	if report["status"] != "warn" || report["timezone"] != "Asia/Ho_Chi_Minh" || len(shared) != 1 ||
		shared[0].(map[string]any)["other_channel_name"] != "Page B" {
		t.Fatalf("report: %v", report)
	}
	planned := 0.0
	for _, day := range report["days"].([]any) {
		planned += day.(map[string]any)["planned"].(float64)
	}
	if planned != 1 {
		t.Fatalf("a post the platform still works on counts as planned: got %v", planned)
	}
	if strings.Contains(mustJSON(t, out), "EAAB_page_token") || strings.Contains(mustJSON(t, out), "encrypted") {
		t.Fatal("health response leaks the page token")
	}

	code, out = call("POST", "/api/v1/channels/"+a.ID+"/health/refresh")
	if code != 200 {
		t.Fatalf("refresh: %d %v", code, out)
	}
	report = out["report"].(map[string]any)
	followers := report["followers"].([]any)
	posts := report["posts"].([]any)
	if len(followers) != 1 || followers[0].(map[string]any)["followers"].(float64) != 1200 ||
		posts[0].(map[string]any)["reactions"].(float64) != 7 || out["collect"] == nil {
		t.Fatalf("refreshed report: %v", out)
	}
	if code, out = call("POST", "/api/v1/channels/"+a.ID+"/health/refresh"); code != 200 || out["skipped"] == nil {
		t.Fatalf("second refresh within the cooldown must not call Facebook again: %d %v", code, out)
	}

	for _, m := range []string{"GET /health", "POST /health/refresh"} {
		parts := strings.SplitN(m, " ", 2)
		if code, _ := call(parts[0], "/api/v1/channels/"+foreign.ID+parts[1]); code != http.StatusNotFound {
			t.Fatalf("%s of another workspace's Page: got %d", m, code)
		}
	}
}

// The same video on a Page and on a channel of another platform is what the product is for, not a repetition.
func TestHealthComparesChannelsOfOnePlatform(t *testing.T) {
	for other, repeated := range map[domain.PlatformType]int{"FACEBOOK": 1, "": 1, "TESTPLAT": 0} {
		f := newExpiringFixture(t)
		enc, _ := f.s.cipher.Encrypt("token")
		connect := func(platform domain.PlatformType, id string) *domain.Channel {
			ch, err := f.s.store.UpsertChannel(f.tenant(t), &domain.Channel{Platform: platform, ExternalID: id, Name: id, EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
			if err != nil {
				t.Fatal(err)
			}
			return ch
		}
		page := connect(domain.PlatformFacebook, "page")
		for _, ch := range []*domain.Channel{page, connect(other, "second")} {
			if _, err := f.s.store.CreatePost(f.tenant(t), &domain.Post{ChannelID: ch.ID, Content: "Clip Tết", MediaType: domain.MediaTypeVideo, MediaURLs: []string{"https://cdn.example/clip.mp4"},
				Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(time.Minute), MaxRetries: 3}); err != nil {
				t.Fatal(err)
			}
		}
		code, body := callAsOwner(t, f.s, f.h, http.MethodGet, "/api/v1/channels/"+page.ID+"/health")
		var got struct {
			Report struct {
				Shared []domain.SharedContent `json:"shared_content"`
			} `json:"report"`
		}
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK || len(got.Report.Shared) != repeated {
			t.Errorf("%q: %d, %d repeated, %v", other, code, len(got.Report.Shared), err)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
