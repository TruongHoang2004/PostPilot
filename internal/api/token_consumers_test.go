package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// These tests pin the HTTP side of using a Facebook token: exact bodies of verify-token, and what a token that
// cannot be decrypted looks like to each endpoint. Written before the credential helper existed.

const undecryptable = "bm90IGEgcmVhbCBjaXBoZXJ0ZXh0IGZvciB0aGlzIGtleQ==" // valid base64, wrong ciphertext

type debugTokenGraph struct {
	body string // "" = transport error
}

func (g debugTokenGraph) RoundTrip(*http.Request) (*http.Response, error) {
	if g.body == "" {
		return nil, errors.New("network is down")
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(g.body))}, nil
}

func facebookChannel(t *testing.T, s *Server, encrypted string) *domain.Channel {
	t.Helper()
	if encrypted == "" {
		encrypted, _ = s.cipher.Encrypt("EAAB_page_token")
	}
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	ch, err := s.store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "Shop A",
		EncryptedAccessToken: encrypted, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func callAsOwner(t *testing.T, s *Server, h http.Handler, method, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	serveTest(t, s, h, rec, httptest.NewRequest(method, path, nil))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func channelStatus(t *testing.T, s *Server, id string) string {
	t.Helper()
	ch, err := s.store.GetChannelByID(domain.WithTenantContext(t.Context(), domain.DefaultTenantContext()), id)
	if err != nil {
		t.Fatal(err)
	}
	return ch.TokenStatus
}

func TestFacebookVerifyTokenResponses(t *testing.T) {
	const full = `{"data":{"app_id":"424242","type":"PAGE","application":"PostPilot","data_access_expires_at":1790000000,"expires_at":0,"is_valid":true,"issued_at":1700000000,"profile_id":"321","scopes":["pages_show_list","pages_manage_posts"],"granular_scopes":[{"scope":"pages_manage_posts"}],"user_id":"9"}}`
	for _, tc := range []struct {
		name, graph string
		broken      bool
		code        int
		body        string // CHANNEL stands for the channel id
		status      string
	}{
		{"valid", full, false, 200, `{"channel_id":"CHANNEL","debug_info":{"is_valid":true,"app_id":"424242","type":"PAGE","expires_at":0,"scopes":["pages_show_list","pages_manage_posts"]},"is_valid":true,"token_status":"ACTIVE"}`, domain.TokenStatusActive},
		{"valid without scopes", `{"data":{"is_valid":true}}`, false, 200, `{"channel_id":"CHANNEL","debug_info":{"is_valid":true,"app_id":"","type":"","expires_at":0,"scopes":null},"is_valid":true,"token_status":"ACTIVE"}`, domain.TokenStatusActive},
		{"invalid", `{"data":{"is_valid":false}}`, false, 200, `{"channel_id":"CHANNEL","error":"token invalid","is_valid":false,"token_status":"EXPIRED"}`, domain.TokenStatusExpired},
		{"transport error", "", false, 200, `{"channel_id":"CHANNEL","error":"token verification unavailable; check connection and retry","is_valid":false,"token_status":"EXPIRED"}`, domain.TokenStatusExpired},
		{"undecryptable", full, true, 500, `{"error":"decrypt token failed"}`, domain.TokenStatusActive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, _ := setupTestServer(t)
			s.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: debugTokenGraph{tc.graph}}))
			token := ""
			if tc.broken {
				token = undecryptable
			}
			ch := facebookChannel(t, s, token)
			code, body := callAsOwner(t, s, h, "POST", "/api/v1/channels/"+ch.ID+"/verify-token")
			if want := strings.ReplaceAll(tc.body, "CHANNEL", ch.ID); code != tc.code || body != want {
				t.Fatalf("got %d %s\nwant %d %s", code, body, tc.code, want)
			}
			if got := channelStatus(t, s, ch.ID); got != tc.status {
				t.Fatalf("status = %s, want %s", got, tc.status)
			}
		})
	}
}

func TestUndecryptableFacebookTokenOverHTTP(t *testing.T) {
	s, h, store := setupTestServer(t)
	ch := facebookChannel(t, s, undecryptable)
	_, cause := s.cipher.Decrypt(undecryptable)
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	post := func(comments ...domain.PostComment) *domain.Post {
		p, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC(), MaxRetries: 3, Comments: comments})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	wantError := func(path, want string) {
		t.Helper()
		code, body := callAsOwner(t, s, h, "POST", path)
		var out struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(body), &out)
		if code != http.StatusBadGateway || out.Error != want {
			t.Fatalf("POST %s = %d %s, want 502 %q", path, code, body, want)
		}
	}

	wantError("/api/v1/posts/"+post().ID+"/publish-now?sync=true", cause.Error())

	published := post(domain.PostComment{Content: "first"})
	_, _ = store.MarkPostPublished(ctx, published.ID, domain.Publication{ExternalPostID: "321_654", PublishedAt: time.Now().UTC()})
	comments, _ := store.ListPostComments(ctx, published.ID)
	_ = store.SetPostCommentResult(ctx, comments[0].ID, domain.CommentFailed, "", "before")
	wantError("/api/v1/posts/"+published.ID+"/comments/retry", "token decryption error")

	wantError("/api/v1/channels/"+ch.ID+"/health/refresh", "Không đọc được số liệu từ Facebook: decrypt page token: "+cause.Error())
	if got := channelStatus(t, s, ch.ID); got != domain.TokenStatusActive {
		t.Fatalf("status = %s", got)
	}
}

// The channel JSON must not grow a field when channels learn to hold expiring credentials.
func TestFacebookChannelJSONFields(t *testing.T) {
	s, h, _ := setupTestServer(t)
	ch := facebookChannel(t, s, "")
	code, body := callAsOwner(t, s, h, "GET", "/api/v1/channels")
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	var list []map[string]any
	if err := json.Unmarshal(out["channels"], &list); err != nil || len(list) != 1 {
		t.Fatalf("channels = %s", out["channels"])
	}
	want := map[string]bool{"id": true, "organization_id": true, "platform": true, "external_id": true, "name": true, "category": true, "masked_token": true,
		"token_status": true, "rate_limit_call_count": true, "rate_limit_total_time": true, "rate_limit_total_cputime": true, "is_active": true, "created_at": true, "updated_at": true}
	for k := range list[0] {
		if !want[k] {
			t.Errorf("unexpected field %q", k)
		}
		delete(want, k)
	}
	if len(want) > 0 || list[0]["id"] != ch.ID {
		t.Fatalf("missing fields %v in %v", want, list[0])
	}
}
