package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

func TestHealthCollectorStoresStatsAndAlertsOnceWhenAPostIsConfirmedMissing(t *testing.T) {
	var alerts []string
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		markup, _ := json.Marshal(body["reply_markup"])
		alerts = append(alerts, body["text"].(string)+string(markup))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tg.Close()

	var calls []string
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v20.0/321":
				_ = json.NewEncoder(w).Encode(map[string]any{"followers_count": 1000, "fan_count": 900})
			case "/v20.0/321_1":
				if !strings.Contains(r.URL.Query().Get("fields"), "shares") {
					t.Errorf("feed post read without shares: %s", r.URL.RawQuery)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"reactions": map[string]any{"data": []any{}, "summary": map[string]any{"total_count": 5}},
					"comments":  map[string]any{"data": []any{}, "summary": map[string]any{"total_count": 3}},
					"shares":    map[string]any{"count": 2},
				})
			case "/v20.0/321_2":
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
					"message": "Unsupported get request. Object with ID '321_2' does not exist", "code": 100, "error_subcode": 33}})
			default:
				t.Errorf("unexpected Graph call %s", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			}
		}},
	})

	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := database.NewInMemoryStore()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	enc, _ := cipher.Encrypt("EAAB_token")
	ch, _ := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "Shop A",
		EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	publish := func(ext string, age time.Duration, comments ...domain.PostComment) *domain.Post {
		at := now.Add(-age)
		p, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "post " + ext, MediaType: domain.MediaTypeNone,
			Status: domain.PostStatusScheduled, ScheduledAt: at, MaxRetries: 3, Comments: comments})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.MarkPostPublished(ctx, p.ID, ext, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fresh := publish("321_1", time.Hour, domain.PostComment{Content: "link in comment"})
	gone := publish("321_2", 5*24*time.Hour)
	publish("321_3", 30*24*time.Hour) // outside the tracked window: never read
	cs, _ := store.ListPostComments(ctx, fresh.ID)
	_ = store.SetPostCommentResult(ctx, cs[0].ID, domain.CommentPosted, "c1", "")

	notif := notifier.NewTelegramNotifier("1:t", "-100", logger).WithAPIBase(tg.URL)
	clock := now
	reg := testRegistry(t, fbClient)
	h := NewHealthCollector(store, testCreds(store, cipher, reg), reg, notif, "https://pp.example", logger).WithClock(func() time.Time { return clock })

	res, err := h.CollectChannel(ctx, *ch)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Snapshot || res.PostsChecked != 2 || res.NewlyMissing != 0 || len(alerts) != 0 {
		t.Fatalf("first run: %+v alerts=%q", res, alerts)
	}
	stats, _ := store.ListPostStats(ctx, []string{fresh.ID, gone.ID})
	if s := stats[fresh.ID]; s.Reactions != 5 || s.Comments != 2 || s.Shares != 2 || s.MissingSince != nil {
		t.Fatalf("own comment must not count as engagement: %+v", s)
	}
	if s := stats[gone.ID]; s.MissingChecks != 1 || s.MissingSince != nil {
		t.Fatalf("one missing answer must not flag the post yet: %+v", s)
	}
	daily, _ := store.ListChannelDailyStats(ctx, ch.ID, now.AddDate(0, 0, -1))
	if len(daily) != 1 || daily[0].Followers != 1000 || daily[0].Fans != 900 || daily[0].Date != "2026-12-23" {
		t.Fatalf("daily snapshot: %+v", daily)
	}

	clock = now.Add(6 * time.Hour)
	if res, err = h.CollectChannel(ctx, *ch); err != nil || res.NewlyMissing != 1 {
		t.Fatalf("second run: %+v %v", res, err)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "Bài không còn trên Facebook") || !strings.Contains(alerts[0], "Shop A") ||
		!strings.Contains(alerts[0], "post="+gone.ID) {
		t.Fatalf("missing alert: %q", alerts)
	}

	clock = now.Add(12 * time.Hour)
	calls = nil
	if _, err = h.CollectChannel(ctx, *ch); err != nil {
		t.Fatal(err)
	}
	if len(alerts) != 1 {
		t.Fatalf("a removed post must be alerted once, got %q", alerts)
	}
	for _, c := range calls {
		if strings.HasSuffix(c, "321_2") || strings.HasSuffix(c, "321_3") {
			t.Fatalf("confirmed-missing or old posts must not be read again: %q", calls)
		}
	}
}

func TestHealthCollectorRefusesAPageWithAnInvalidToken(t *testing.T) {
	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	empty, err := domain.NewPublisherRegistry()
	if err != nil {
		t.Fatal(err)
	}
	h := NewHealthCollector(database.NewInMemoryStore(), testCreds(database.NewInMemoryStore(), cipher, empty), empty, notifier.NewTelegramNotifier("", "", logger), "", logger)
	_, err = h.CollectChannel(context.Background(), domain.Channel{IsActive: true, TokenStatus: domain.TokenStatusExpired})
	if err != ErrHealthChannelUnusable {
		t.Fatalf("got %v", err)
	}
}

func TestSafeErrorDropsTheRequestURLWithTheToken(t *testing.T) {
	err := &url.Error{Op: "Get", URL: "https://graph.facebook.com/v20.0/1?access_token=SECRET", Err: io.ErrUnexpectedEOF}
	if got := safeError(fmt.Errorf("wrapped: %w", err)); strings.Contains(got, "SECRET") || !strings.Contains(got, "unexpected EOF") {
		t.Fatalf("got %q", got)
	}
}
