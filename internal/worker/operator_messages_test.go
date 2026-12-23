package worker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// These tests pin the exact Telegram text operators receive for Facebook, character by character.
// They were written against the code before the platform descriptor existed and must keep passing
// unchanged: a wording change for FACEBOOK is a product decision, never a side effect of a refactor.

// messageFixture runs the worker against a fake Graph API and records every Telegram text it sends.
type messageFixture struct {
	ctx      context.Context
	cfg      *config.Config
	store    *database.InMemoryStore
	cipher   *crypto.TokenCipher
	registry *domain.PublisherRegistry
	notif    *notifier.TelegramNotifier
	logger   *slog.Logger
	channel  *domain.Channel
	texts    []string
}

func newMessageFixture(t *testing.T, graph http.HandlerFunc) *messageFixture {
	t.Helper()
	old := commentDelays
	commentDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { commentDelays = old })

	f := &messageFixture{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode telegram request: %v", err)
		}
		f.texts = append(f.texts, body.Text)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(tg.Close)

	f.ctx = domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	f.cfg = config.Load()
	f.cfg.FrontendURL = "https://studio.example"
	f.store = database.NewInMemoryStore()
	f.cipher, _ = crypto.NewTokenCipher(f.cfg.TokenEncryptionKey)
	f.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: mockRoundTripper{fn: graph}}))
	f.notif = notifier.NewTelegramNotifier("1:t", "-100", f.logger).WithAPIBase(tg.URL)

	enc, _ := f.cipher.Encrypt("EAAB_token")
	ch, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "Shop A", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	f.channel = ch
	return f
}

func (f *messageFixture) processor() *Processor {
	return NewProcessor(f.cfg, f.store, redis.NewInMemoryClient(), f.cipher, f.registry, f.notif, f.logger)
}

func (f *messageFixture) scheduler() *Scheduler {
	return NewScheduler(f.cfg, f.store, redis.NewInMemoryClient(), f.cipher, f.registry, f.notif, f.logger)
}

func (f *messageFixture) post(t *testing.T, comments ...string) *domain.Post {
	t.Helper()
	drafts := make([]domain.PostComment, 0, len(comments))
	for _, c := range comments {
		drafts = append(drafts, domain.PostComment{Content: c})
	}
	post, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel.ID, Content: "hello\nworld", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3, Comments: drafts})
	if err != nil {
		t.Fatal(err)
	}
	return post
}

func (f *messageFixture) wantTexts(t *testing.T, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(f.texts, want) {
		t.Fatalf("operator messages changed\n got: %q\nwant: %q", f.texts, want)
	}
}

func graphError(w http.ResponseWriter, status, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "type": "OAuthException", "code": code, "fbtrace_id": "T1"}})
}

func graphID(w http.ResponseWriter, id string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id})
}

func TestFacebookSuccessNoticeWithoutComments(t *testing.T) {
	f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) { graphID(w, "321_654") })
	post := f.post(t)
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTexts(t, "✅ [PostPilot] Đã đăng bài\n\n"+
		"Page: Shop A\nNội dung: hello world\nFacebook: https://facebook.com/321_654\n"+
		"PostPilot: "+post.ID+" (https://studio.example)")
}

func TestFacebookSuccessNoticeWithComments(t *testing.T) {
	f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) { graphID(w, "321_654") })
	post := f.post(t, "first", "second")
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTexts(t, "✅ [PostPilot] Đã đăng bài\n\n"+
		"Page: Shop A\nNội dung: hello world\nFacebook: https://facebook.com/321_654\n"+
		"PostPilot: "+post.ID+" (https://studio.example)\nBình luận: 2/2 đã đăng")
}

func TestFacebookCommentFailureAlert(t *testing.T) {
	f := newMessageFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/comments") {
			_ = r.ParseForm()
			if r.PostForm.Get("message") == "first" {
				graphError(w, http.StatusForbidden, 200, "no permission")
				return
			}
		}
		graphID(w, "321_654")
	})
	post := f.post(t, "first", "second")
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	f.wantTexts(t,
		"✅ [PostPilot] Đã đăng bài\n\n"+
			"Page: Shop A\nNội dung: hello world\nFacebook: https://facebook.com/321_654\n"+
			"PostPilot: "+post.ID+" (https://studio.example)\nBình luận: 1/2 đã đăng",
		"🚨 [PostPilot] Bình luận tự động lỗi\n\n"+
			"Page: Shop A\nBài: "+post.ID+" (https://studio.example)\nFacebook: https://facebook.com/321_654\n\n"+
			"#1 “first”: meta graph api error (http=403, code=200, subcode=0, type=OAuthException, trace=T1): no permission\n\n"+
			"Bài vẫn đã đăng. Mở bài trong PostPilot và bấm \"Thử lại bình luận lỗi\".")
}

func TestFacebookTokenInvalidAlertWhilePublishing(t *testing.T) {
	f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		graphError(w, http.StatusBadRequest, 190, "token expired")
	})
	post := f.post(t)
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
		t.Fatal("want a publish error")
	}
	const cause = "meta graph api error (http=400, code=190, subcode=0, type=OAuthException, trace=T1): token expired"
	f.wantTexts(t,
		"🚨 [PostPilot] Token Page hết hạn khi đăng bài\n\n"+
			"Page: Shop A (321, FACEBOOK)\nBài: "+post.ID+" (https://studio.example)\nLỗi: "+cause+"\n\n"+
			"Cần kết nối lại Facebook cho Page này.",
		"🚨 [PostPilot] Đăng bài thất bại\n\n"+
			"Page: Shop A (321)\nBài: "+post.ID+" (https://studio.example)\nNội dung: hello world\nLần thử: 1/3\nLỗi: "+cause)
}

func TestFacebookPermanentFailureAlert(t *testing.T) {
	f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		graphError(w, http.StatusForbidden, 200, "no permission")
	})
	post := f.post(t)
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
		t.Fatal("want a publish error")
	}
	f.wantTexts(t, "🚨 [PostPilot] Đăng bài thất bại\n\n"+
		"Page: Shop A (321)\nBài: "+post.ID+" (https://studio.example)\nNội dung: hello world\nLần thử: 1/3\n"+
		"Lỗi: meta graph api error (http=403, code=200, subcode=0, type=OAuthException, trace=T1): no permission")
}

func TestFacebookTokenHealthAlert(t *testing.T) {
	for _, tc := range []struct{ name, account, note string }{
		{"without connected account", "", ""},
		{"with connected account", "Nguyen Van A", "\nKết nối qua: Nguyen Van A"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":{"is_valid":false}}`))
			})
			if tc.account != "" {
				conn, err := f.store.UpsertConnection(f.ctx, &domain.ChannelConnection{Platform: domain.PlatformFacebook, AccountID: "fb-1", AccountName: tc.account})
				if err != nil {
					t.Fatal(err)
				}
				ch := *f.channel
				ch.ConnectionID = conn.ID
				if _, err := f.store.UpsertChannel(f.ctx, &ch); err != nil {
					t.Fatal(err)
				}
			}
			f.scheduler().CheckAllChannelTokens(f.ctx)
			f.wantTexts(t, "🚨 [PostPilot] Token Page hết hạn hoặc bị thu hồi\n\n"+
				"Page: Shop A (321, FACEBOOK)"+tc.note+"\n"+
				"Token không còn hợp lệ. Cần kết nối lại Facebook cho Page này trong PostPilot.")
		})
	}
}
