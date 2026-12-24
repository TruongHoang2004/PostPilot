package worker

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/platform"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

type mockRoundTripper struct {
	fn http.HandlerFunc
}

func (m mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	m.fn(rec, req)
	return rec.Result(), nil
}

func testRegistry(t *testing.T, fbClient *facebook.Client) *domain.PublisherRegistry {
	t.Helper()
	registry, err := platform.NewRegistry(platform.Deps{Facebook: fbClient})
	if err != nil {
		t.Fatal(err)
	}
	return registry
}

func TestSchedulerAndProcessorEndToEnd(t *testing.T) {
	cfg := config.Load()
	cfg.RateLimitThresholdPercent = 80
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	store := database.NewInMemoryStore()
	redisClient := redis.NewInMemoryClient()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{
			fn: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Page-Usage", `{"call_count":15,"total_cputime":10,"total_time":12}`)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "998877_112233",
				})
			},
		},
	})
	notif := notifier.NewTelegramNotifier("", "", logger)

	encToken, _ := cipher.Encrypt("EAAB_permanent_page_token")
	channel, err := store.UpsertChannel(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), &domain.Channel{
		Platform:             domain.PlatformFacebook,
		ExternalID:           "998877",
		Name:                 "Happy Darwin Tech Channel",
		Category:             "Software Company",
		EncryptedAccessToken: encToken,
		TokenStatus:          domain.TokenStatusActive,
		IsActive:             true,
	})
	if err != nil {
		t.Fatalf("upsert channel error: %v", err)
	}

	post, err := store.CreatePost(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), &domain.Post{
		ChannelID:   channel.ID,
		Content:     "Automated end-to-end testing post in Go!",
		MediaType:   domain.MediaTypeNone,
		Status:      domain.PostStatusScheduled,
		ScheduledAt: time.Now().UTC().Add(-1 * time.Minute),
		MaxRetries:  3,
	})
	if err != nil {
		t.Fatalf("create post error: %v", err)
	}

	sched := NewScheduler(cfg, store, redisClient, testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger)
	proc := NewProcessor(cfg, store, redisClient, testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger)

	enqueued := sched.ScanAndEnqueueDuePosts(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()))
	if enqueued != 1 {
		t.Fatalf("expected 1 post enqueued, got %d", enqueued)
	}

	job, err := redisClient.DequeuePublishJob(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), domain.QueueTierFast, 1)
	if err != nil {
		t.Fatalf("dequeue error: %v", err)
	}

	if err := proc.ProcessPostByID(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), job.PostID); err != nil {
		t.Fatalf("process post error: %v", err)
	}

	updatedPost, _ := store.GetPostByID(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), post.ID)
	if updatedPost.Status != domain.PostStatusPublished {
		t.Fatalf("expected post status PUBLISHED, got %s", updatedPost.Status)
	}
	if updatedPost.ExternalPostID != "998877_112233" {
		t.Fatalf("expected external_post_id 998877_112233, got %s", updatedPost.ExternalPostID)
	}

	logs, _ := store.ListPublishLogsByPost(domain.WithTenantContext(context.Background(), domain.DefaultTenantContext()), post.ID)
	if len(logs) != 1 || logs[0].Action != "PUBLISH_FEED" {
		t.Fatalf("expected 1 PUBLISH_FEED log entry, got %+v", logs)
	}
}
func TestSchedulerAndProcessorOtherOrganization(t *testing.T) {
	cfg := config.Load()
	cfg.RateLimitThresholdPercent = 80
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	store := database.NewInMemoryStore()
	_, _ = store.CreateOrganization(t.Context(), &domain.Organization{ID: "workspace-b", Name: "Workspace B"}, domain.DefaultUserID)
	redisClient := redis.NewInMemoryClient()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{
			fn: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Page-Usage", `{"call_count":15,"total_cputime":10,"total_time":12}`)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "998877_112233",
				})
			},
		},
	})
	notif := notifier.NewTelegramNotifier("", "", logger)

	encToken, _ := cipher.Encrypt("EAAB_permanent_page_token")
	channel, err := store.UpsertChannel(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), &domain.Channel{
		Platform:             domain.PlatformFacebook,
		ExternalID:           "998877",
		Name:                 "Happy Darwin Tech Channel",
		Category:             "Software Company",
		EncryptedAccessToken: encToken,
		TokenStatus:          domain.TokenStatusActive,
		IsActive:             true,
	})
	if err != nil {
		t.Fatalf("upsert channel error: %v", err)
	}

	post, err := store.CreatePost(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), &domain.Post{
		ChannelID:   channel.ID,
		Content:     "Automated end-to-end testing post in Go!",
		MediaType:   domain.MediaTypeNone,
		Status:      domain.PostStatusScheduled,
		ScheduledAt: time.Now().UTC().Add(-1 * time.Minute),
		MaxRetries:  3,
	})
	if err != nil {
		t.Fatalf("create post error: %v", err)
	}

	sched := NewScheduler(cfg, store, redisClient, testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger)
	proc := NewProcessor(cfg, store, redisClient, testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger)

	enqueued := sched.ScanAndEnqueueDuePosts(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}))
	if enqueued != 1 {
		t.Fatalf("expected 1 post enqueued, got %d", enqueued)
	}

	job, err := redisClient.DequeuePublishJob(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), domain.QueueTierFast, 1)
	if err != nil {
		t.Fatalf("dequeue error: %v", err)
	}

	if job.OrganizationID != "workspace-b" {
		t.Fatalf("job missing tenant: %+v", job)
	}
	if err := proc.ProcessPostByID(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), job.PostID); err != nil {
		t.Fatalf("process post error: %v", err)
	}

	updatedPost, _ := store.GetPostByID(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), post.ID)
	if updatedPost.Status != domain.PostStatusPublished {
		t.Fatalf("expected post status PUBLISHED, got %s", updatedPost.Status)
	}
	if updatedPost.ExternalPostID != "998877_112233" {
		t.Fatalf("expected external_post_id 998877_112233, got %s", updatedPost.ExternalPostID)
	}

	logs, _ := store.ListPublishLogsByPost(domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "workspace-b"}), post.ID)
	if len(logs) != 1 || logs[0].Action != "PUBLISH_FEED" {
		t.Fatalf("expected 1 PUBLISH_FEED log entry, got %+v", logs)
	}
}

func TestComputeBackoffDuration(t *testing.T) {
	d1 := ComputeBackoffDuration(1)
	if d1 != 1*time.Minute {
		t.Fatalf("expected 1m for attempt 1, got %v", d1)
	}
	d2 := ComputeBackoffDuration(2)
	if d2 != 5*time.Minute {
		t.Fatalf("expected 5m for attempt 2, got %v", d2)
	}
	d3 := ComputeBackoffDuration(3)
	if d3 != 15*time.Minute {
		t.Fatalf("expected 15m for attempt 3, got %v", d3)
	}
	d4 := ComputeBackoffDuration(4)
	if d4 != 15*time.Minute {
		t.Fatalf("expected 15m for attempt 4, got %v", d4)
	}
}

// A post scheduled from the library with "delete after publish" must soft-delete its library item
// when the worker publishes it, while a post without the flag only bumps the publish counter.
func TestProcessorArchivesLibraryItemAfterPublish(t *testing.T) {
	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := database.NewInMemoryStore()
	redisClient := redis.NewInMemoryClient()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "555_777"})
		}},
	})
	notif := notifier.NewTelegramNotifier("", "", logger)
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	encToken, _ := cipher.Encrypt("EAAB_permanent_page_token")
	channel, err := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "555", Name: "Library channel", EncryptedAccessToken: encToken, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	keepItem, _ := store.CreateLibraryItem(ctx, &domain.LibraryItem{Title: "keep", Content: "keep", MediaType: domain.MediaTypeNone})
	dropItem, _ := store.CreateLibraryItem(ctx, &domain.LibraryItem{Title: "drop", Content: "drop", MediaType: domain.MediaTypeNone})
	mk := func(item *domain.LibraryItem, flag bool) *domain.Post {
		p, err := store.CreatePost(ctx, &domain.Post{ChannelID: channel.ID, Content: item.Content, MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3, LibraryItemID: item.ID, DeleteAfterPublish: flag})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	keepPost, dropPost := mk(keepItem, false), mk(dropItem, true)

	proc := NewProcessor(cfg, store, redisClient, testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger)
	for _, p := range []*domain.Post{keepPost, dropPost} {
		if err := proc.ProcessPostByID(ctx, p.ID); err != nil {
			t.Fatalf("process %s: %v", p.ID, err)
		}
	}
	// Re-processing a published post is a no-op and must not inflate the counter.
	if err := proc.ProcessPostByID(ctx, dropPost.ID); err != nil {
		t.Fatal(err)
	}
	kept, _ := store.GetLibraryItem(ctx, keepItem.ID)
	dropped, _ := store.GetLibraryItem(ctx, dropItem.ID)
	if kept.Archived() || kept.PublishCount != 1 {
		t.Fatalf("item without the flag must stay active and count once: %+v", kept)
	}
	if !dropped.Archived() || dropped.PublishCount != 1 {
		t.Fatalf("item with the flag must be soft-deleted after publishing: %+v", dropped)
	}
}

// runCommentCase publishes one post carrying two comments against a fake Graph API. The fake
// answers comment calls through commentReply (by message) and records every path it sees.
func runCommentCase(t *testing.T, commentReply func(w http.ResponseWriter, form url.Values), mkDrafts ...func(ctx context.Context, store *database.InMemoryStore) []domain.PostComment) ([]domain.PostComment, *domain.Post, []string) {
	t.Helper()
	old := DefaultLimits.CommentDelays
	DefaultLimits.CommentDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { DefaultLimits.CommentDelays = old })

	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := database.NewInMemoryStore()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	var paths []string
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/comments") {
				_ = r.ParseForm()
				commentReply(w, r.PostForm)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "321_654"})
		}},
	})
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	enc, _ := cipher.Encrypt("EAAB_token")
	ch, err := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "c", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	drafts := []domain.PostComment{{Content: "first"}, {Content: "second"}}
	if len(mkDrafts) > 0 {
		drafts = mkDrafts[0](ctx, store)
	}
	post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3,
		Comments: drafts})
	if err != nil {
		t.Fatal(err)
	}
	proc := NewProcessor(cfg, store, redis.NewInMemoryClient(), testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notifier.NewTelegramNotifier("", "", logger), logger)
	if err := proc.ProcessPostByID(ctx, post.ID); err != nil {
		t.Fatalf("process: %v", err)
	}
	got, _ := store.GetPostByID(ctx, post.ID)
	comments, _ := store.ListPostComments(ctx, post.ID)
	return comments, got, paths
}

func TestProcessorPostsEveryCommentInOrderAfterPublish(t *testing.T) {
	comments, post, paths := runCommentCase(t, func(w http.ResponseWriter, form url.Values) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "c_" + form.Get("message")})
	})
	if post.Status != domain.PostStatusPublished {
		t.Fatalf("want PUBLISHED, got %s", post.Status)
	}
	if len(comments) != 2 || comments[0].Status != domain.CommentPosted || comments[1].Status != domain.CommentPosted ||
		comments[0].ExternalCommentID != "c_first" || comments[1].ExternalCommentID != "c_second" {
		t.Fatalf("want both comments POSTED in order, got %+v", comments)
	}
	if len(paths) != 3 || paths[1] != "/v20.0/321_654/comments" || paths[2] != "/v20.0/321_654/comments" {
		t.Fatalf("comments must target the published post id, got %v", paths)
	}
}

func TestProcessorOneDeniedCommentDoesNotBlockTheOthersOrThePost(t *testing.T) {
	comments, post, paths := runCommentCase(t, func(w http.ResponseWriter, form url.Values) {
		if form.Get("message") == "first" {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "no permission", "code": 200}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "c_second"})
	})
	if post.Status != domain.PostStatusPublished {
		t.Fatalf("a comment failure must not touch the post status, got %s", post.Status)
	}
	if comments[0].Status != domain.CommentFailed || comments[0].Error == "" || comments[1].Status != domain.CommentPosted {
		t.Fatalf("want first FAILED with an error and second POSTED, got %+v", comments)
	}
	if len(paths) != 3 {
		t.Fatalf("a permission error is permanent and must not be retried, calls=%v", paths)
	}
}

func TestProcessorSendsImageAttachmentFromMediaAssetAndKeepsAllLinksInMessage(t *testing.T) {
	var got url.Values
	msg := "Xem https://a.example/x và https://b.example/y"
	comments, _, _ := runCommentCase(t, func(w http.ResponseWriter, form url.Values) {
		got = form
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "c_1"})
	}, func(ctx context.Context, store *database.InMemoryStore) []domain.PostComment {
		asset, err := store.CreateMediaAsset(ctx, &domain.MediaAsset{FileName: "p.jpg", StorageKey: "k/p.jpg", PublicURL: "https://cdn.example/p.jpg", MimeType: "image/jpeg"})
		if err != nil {
			t.Fatal(err)
		}
		return []domain.PostComment{{Content: msg, Attachments: []domain.CommentAttachment{{MediaAssetID: asset.ID}}}}
	})
	if got.Get("attachment_url") != "https://cdn.example/p.jpg" || got.Get("message") != msg {
		t.Fatalf("want the asset's public_url as attachment_url and both links kept in the message, got %v", got)
	}
	if len(comments) != 1 || comments[0].Status != domain.CommentPosted || len(comments[0].Attachments) != 1 || comments[0].Attachments[0].URL != "https://cdn.example/p.jpg" {
		t.Fatalf("comment must be POSTED with its resolved attachment, got %+v", comments)
	}
}

func TestRetryFailedCommentsPostsOnlyTheFailedOnesOnce(t *testing.T) {
	old := DefaultLimits.CommentDelays
	DefaultLimits.CommentDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { DefaultLimits.CommentDelays = old })

	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := database.NewInMemoryStore()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	deny := true
	var commentCalls []string
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/comments") {
				_ = r.ParseForm()
				msg := r.PostForm.Get("message")
				commentCalls = append(commentCalls, msg)
				if msg == "first" && deny {
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "no permission", "code": 200}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "c_" + msg})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "321_654"})
		}},
	})
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	enc, _ := cipher.Encrypt("EAAB_token")
	ch, _ := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "c", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3,
		Comments: []domain.PostComment{{Content: "first"}, {Content: "second"}}})
	if err != nil {
		t.Fatal(err)
	}
	proc := NewProcessor(cfg, store, redis.NewInMemoryClient(), testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notifier.NewTelegramNotifier("", "", logger), logger)

	// Not published yet: nothing to retry.
	if _, err := proc.RetryFailedComments(ctx, post.ID); !errors.Is(err, ErrCommentsNotRetryable) {
		t.Fatalf("retry before publishing must be refused, got %v", err)
	}
	if err := proc.ProcessPostByID(ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	if c, _ := store.ListPostComments(ctx, post.ID); c[0].Status != domain.CommentFailed || c[1].Status != domain.CommentPosted {
		t.Fatalf("setup: want first FAILED and second POSTED, got %+v", c)
	}

	deny, commentCalls = false, nil
	tried, err := proc.RetryFailedComments(ctx, post.ID)
	if err != nil || tried != 1 || len(commentCalls) != 1 || commentCalls[0] != "first" {
		t.Fatalf("retry must post only the failed comment, tried=%d calls=%v err=%v", tried, commentCalls, err)
	}
	c, _ := store.ListPostComments(ctx, post.ID)
	if c[0].Status != domain.CommentPosted || c[0].ExternalCommentID != "c_first" || c[0].Error != "" {
		t.Fatalf("retried comment must be POSTED, got %+v", c[0])
	}
	if got, _ := store.GetPostByID(ctx, post.ID); got.Status != domain.PostStatusPublished {
		t.Fatalf("retry must not touch the post, got %s", got.Status)
	}

	// Nothing failed any more: a second click does nothing.
	commentCalls = nil
	if tried, err := proc.RetryFailedComments(ctx, post.ID); err != nil || tried != 0 || len(commentCalls) != 0 {
		t.Fatalf("second retry must be a no-op, tried=%d calls=%v err=%v", tried, commentCalls, err)
	}
	if ok, _ := store.ClaimFailedComment(ctx, c[0].ID); ok {
		t.Fatal("a POSTED comment must not be claimable")
	}
}

func TestPublishSendsOneShortNoticeWithTheCommentResult(t *testing.T) {
	var texts []string
	tg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		texts = append(texts, body["text"].(string))
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer tg.Close()
	old := DefaultLimits.CommentDelays
	DefaultLimits.CommentDelays = []time.Duration{time.Millisecond}
	t.Cleanup(func() { DefaultLimits.CommentDelays = old })

	cfg := config.Load()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := database.NewInMemoryStore()
	cipher, _ := crypto.NewTokenCipher(cfg.TokenEncryptionKey)
	fbClient := facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: mockRoundTripper{fn: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/comments") {
				_ = r.ParseForm()
				if r.PostForm.Get("message") == "first" {
					w.WriteHeader(http.StatusForbidden)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "no permission", "code": 200}})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "c1"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "321_654"})
		}},
	})
	ctx := domain.WithTenantContext(context.Background(), domain.DefaultTenantContext())
	enc, _ := cipher.Encrypt("EAAB_token")
	ch, _ := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "321", Name: "Shop A", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	post, _ := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "hello\nworld", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC().Add(-time.Minute), MaxRetries: 3,
		Comments: []domain.PostComment{{Content: "first"}, {Content: "second"}}})
	notif := notifier.NewTelegramNotifier("1:t", "-100", logger).WithAPIBase(tg.URL)
	if err := NewProcessor(cfg, store, redis.NewInMemoryClient(), testCreds(store, cipher, testRegistry(t, fbClient)), testRegistry(t, fbClient), notif, logger).ProcessPostByID(ctx, post.ID); err != nil {
		t.Fatal(err)
	}
	want := "⚠️ Đã đăng · Shop A\nhttps://facebook.com/321_654\nBình luận: 1/2\nLỗi bình luận 1: Page thiếu quyền, cần kết nối lại Facebook"
	if len(texts) != 1 || texts[0] != want {
		t.Fatalf("want one message %q, got %q", want, texts)
	}
}
