package worker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

func TestFailureNoticeNamesTheStageTheReasonAndLinksToThePost(t *testing.T) {
	type message struct {
		Text   string `json:"text"`
		Markup struct {
			Rows [][]struct {
				URL string `json:"url"`
			} `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	var got []message
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m message
		_ = json.NewDecoder(r.Body).Decode(&m)
		got = append(got, m)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tg.Close()
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Host == "rupload.facebook.com" {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Video too short", "code": 1363}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"video_id": "9", "upload_url": "https://rupload.facebook.com/video-upload/9"})
		}},
	})
	cfg := config.Load()
	cfg.FrontendURL = "https://pp.example"
	logger := slog.New(slog.DiscardHandler)
	store := database.NewInMemoryStore()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	enc, _ := cipher.Encrypt("EAAB_token")
	proc := NewProcessor(cfg, store, redis.NewInMemoryClient(), testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notifier.NewTelegramNotifier("1:t", "-100", logger).WithAPIBase(tg.URL), logger)
	reel := func(ext string, token string) *domain.Post {
		ch, _ := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: ext, Name: "Shop " + ext, EncryptedAccessToken: enc, TokenStatus: token, IsActive: true})
		_ = store.UpdateChannelTokenStatus(ctx, ch.ID, token, time.Now())
		post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeReel, MediaURLs: []string{"https://cdn.example/a.mp4"},
			Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3})
		if err != nil {
			t.Fatal(err)
		}
		return post
	}

	uploading := reel("1", domain.TokenStatusActive)
	_ = proc.ProcessPostByID(ctx, uploading.ID)
	// A Page that is already disconnected never reaches Facebook: it must be reported all the same.
	disconnected := reel("2", domain.TokenStatusExpired)
	_ = proc.ProcessPostByID(ctx, disconnected.ID)

	want := []string{
		"❌ Đăng lỗi · Shop 1\nKhâu: Tải video lên Facebook\nLý do: Video too short (mã 1363)",
		"❌ Đăng lỗi · Shop 2\nKhâu: Kiểm tra kết nối Page\nLý do: Page mất kết nối, cần kết nối lại Facebook",
	}
	if len(got) != len(want) {
		t.Fatalf("want %d messages, got %+v", len(want), got)
	}
	for i, post := range []*domain.Post{uploading, disconnected} {
		if got[i].Text != want[i] {
			t.Errorf("message %d = %q, want %q", i, got[i].Text, want[i])
		}
		link := ""
		if len(got[i].Markup.Rows) == 1 {
			link = got[i].Markup.Rows[0][0].URL
		}
		if !strings.HasPrefix(link, "https://pp.example/?org="+post.OrganizationID+"&post="+post.ID) || post.OrganizationID == "" {
			t.Errorf("message %d links to %q", i, link)
		}
	}
}

func TestFailedStage(t *testing.T) {
	step := func(action string, err error) domain.PublishStepOutcome {
		return domain.PublishStepOutcome{Action: action, Error: err}
	}
	fail := errors.New("x")
	for want, steps := range map[string][]domain.PublishStepOutcome{
		stageContent:             nil,
		"Đăng bài viết":          {step("PUBLISH_FEED", fail)},
		"Tải ảnh 2 của album":    {step("UPLOAD_ALBUM_PHOTO_1", nil), step("UPLOAD_ALBUM_PHOTO_2", fail)},
		"Mở phiên tải video":     {step("REEL_UPLOAD_START", nil)}, // answered without a video id
		"Tải video lên Facebook": {step("CHUNK_VIDEO_START", nil), step("CHUNK_VIDEO_TRANSFER_3", fail)},
		"Xuất bản video":         {step("REEL_UPLOAD_START", nil), step("REEL_UPLOAD_TRANSFER", nil), step("REEL_UPLOAD_FINISH", fail)},
		"named by its adapter":   {{Action: "PUBLISH_FEED", Stage: "an earlier one"}, {Action: "PUBLISH_FEED", Stage: "named by its adapter", Error: fail}},
	} {
		if got := failedStage(&domain.PublishResult{Steps: steps}); got != want {
			t.Errorf("failedStage(%v) = %q, want %q", steps, got, want)
		}
	}
}
