package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
)

// Errors returned by HealthCollector.CollectChannel.
var (
	ErrHealthChannelUnusable = errors.New("page is inactive or its token is invalid")
	ErrHealthUnsupported     = errors.New("platform does not expose page statistics")
)

// HealthCollector reads each Page's audience and its recent posts' engagement from the platform and
// stores them for the per-Page health report. A post the platform reports missing at
// domain.HealthMissingConfirm consecutive checks is flagged once, with a Telegram alert.
type HealthCollector struct {
	store       database.Store
	cipher      *crypto.TokenCipher
	registry    *domain.PublisherRegistry
	notifier    *notifier.TelegramNotifier
	frontendURL string
	logger      *slog.Logger
	now         func() time.Time
}

// NewHealthCollector builds a collector over the given adapter registry.
func NewHealthCollector(store database.Store, cipher *crypto.TokenCipher, registry *domain.PublisherRegistry,
	notif *notifier.TelegramNotifier, frontendURL string, logger *slog.Logger) *HealthCollector {
	return &HealthCollector{store: store, cipher: cipher, registry: registry, notifier: notif,
		frontendURL: frontendURL, logger: logger, now: time.Now}
}

// WithClock replaces the clock (tests).
func (h *HealthCollector) WithClock(now func() time.Time) *HealthCollector {
	h.now = now
	return h
}

// CollectResult summarizes one Page's collection.
type CollectResult struct {
	Snapshot     bool     `json:"snapshot"`
	PostsChecked int      `json:"posts_checked"`
	NewlyMissing int      `json:"newly_missing"`
	Errors       []string `json:"errors,omitempty"`
}

// CollectAll collects every usable Page of every workspace.
func (h *HealthCollector) CollectAll(ctx context.Context) {
	orgs, err := h.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		h.logger.Error("Page health: cannot list workspaces", "error", err)
		return
	}
	for _, org := range orgs {
		scoped := domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID})
		channels, err := h.store.ListChannels(scoped)
		if err != nil {
			h.logger.Error("Page health: cannot list channels", "organization_id", org.ID, "error", err)
			continue
		}
		for _, ch := range channels {
			if !ch.IsUsable() {
				continue
			}
			res, err := h.CollectChannel(scoped, ch)
			if err != nil {
				if !errors.Is(err, ErrHealthUnsupported) {
					h.logger.Warn("Page health collection failed", "channel_id", ch.ID, "error", err)
				}
				continue
			}
			attrs := []any{"channel_id", ch.ID, "posts_checked", res.PostsChecked, "newly_missing", res.NewlyMissing, "errors", len(res.Errors)}
			if len(res.Errors) > 0 {
				attrs = append(attrs, "first_errors", res.Errors[:min(len(res.Errors), 3)])
			}
			h.logger.Info("Page health collected", attrs...)
		}
	}
}

// CollectChannel reads one Page now. ctx must carry the Page's tenant.
func (h *HealthCollector) CollectChannel(ctx context.Context, ch domain.Channel) (*CollectResult, error) {
	if !ch.IsUsable() {
		return nil, ErrHealthChannelUnusable
	}
	publisher, err := h.registry.Get(ch.Platform)
	if err != nil {
		return nil, ErrHealthUnsupported
	}
	reader, ok := publisher.(domain.PageStatsReader)
	if !ok {
		return nil, ErrHealthUnsupported
	}
	token, err := h.cipher.Decrypt(ch.EncryptedAccessToken)
	if err != nil {
		return nil, fmt.Errorf("decrypt page token: %w", err)
	}
	now := h.now().UTC()
	res := &CollectResult{}

	snap, err := reader.PageSnapshot(ctx, domain.PageStatsRequest{Channel: ch, AccessToken: token})
	if err != nil {
		if stop := mustStop(err); stop {
			return nil, err
		}
		res.Errors = append(res.Errors, "page: "+safeError(err))
	} else {
		if err := h.store.UpsertChannelDailyStat(ctx, &domain.ChannelDailyStat{ChannelID: ch.ID, Date: now.Format("2006-01-02"),
			Followers: snap.Followers, Fans: snap.Fans, CapturedAt: now}); err != nil {
			return nil, fmt.Errorf("store page snapshot: %w", err)
		}
		res.Snapshot = true
	}

	from := now.Add(-domain.HealthTrackedAge - 24*time.Hour)
	posts, err := h.store.QueryPosts(ctx, domain.PostQuery{Statuses: []string{domain.PostStatusPublished},
		ChannelIDs: []string{ch.ID}, From: &from, Limit: domain.MaxPostQueryLimit})
	if err != nil {
		return nil, fmt.Errorf("list published posts: %w", err)
	}
	ids := make([]string, 0, len(posts))
	for _, p := range posts {
		ids = append(ids, p.ID)
	}
	stats, err := h.store.ListPostStats(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load post stats: %w", err)
	}

	for i := range posts {
		p := &posts[i]
		if p.ExternalPostID == "" || p.PublishedAt == nil {
			continue
		}
		st, ok := stats[p.ID]
		if !ok {
			st = domain.PostStat{PostID: p.ID, ChannelID: ch.ID}
		}
		if !st.NeedsCheck(*p.PublishedAt, now) {
			continue
		}
		e, err := reader.PostEngagement(ctx, domain.PostStatsRequest{Channel: ch, AccessToken: token,
			ExternalPostID: p.ExternalPostID, MediaType: p.MediaType})
		if err != nil {
			if mustStop(err) {
				res.Errors = append(res.Errors, "stopped: "+safeError(err))
				break
			}
			res.Errors = append(res.Errors, p.ID+": "+safeError(err))
			continue
		}
		own := 0
		if e.Comments > 0 {
			if comments, err := h.store.ListPostComments(ctx, p.ID); err == nil {
				for _, c := range comments {
					if c.Status == domain.CommentPosted {
						own++
					}
				}
			}
		}
		newlyMissing := st.ApplyEngagement(*e, own, now)
		if err := h.store.UpsertPostStat(ctx, &st); err != nil {
			return nil, fmt.Errorf("store post stats: %w", err)
		}
		res.PostsChecked++
		if newlyMissing {
			res.NewlyMissing++
			h.alertMissing(ctx, ch, p)
		}
	}
	return res, nil
}

// safeError drops the request URL from transport errors: Graph calls carry the Page token in the query.
func safeError(err error) string {
	var u *url.Error
	if errors.As(err, &u) {
		return u.Op + ": " + u.Err.Error()
	}
	return err.Error()
}

// mustStop: rate limits and dead tokens end a Page's run; other errors only skip one read.
func mustStop(err error) bool {
	var platErr domain.PublisherError
	return errors.As(err, &platErr) && (platErr.IsRateLimited() || platErr.IsTokenInvalid())
}

func (h *HealthCollector) alertMissing(ctx context.Context, ch domain.Channel, p *domain.Post) {
	link := ""
	if h.frontendURL != "" {
		link = "\nXem sức khoẻ Page: " + h.frontendURL + "/?page=" + ch.ID
	}
	_ = h.notifier.SendAlert(ctx, "Bài đăng không còn trên Facebook", fmt.Sprintf(
		"Page: %s (%s)\nBài: %s\nĐăng lúc: %s\nMã bài PostPilot: %s\n\nFacebook báo bài không còn tồn tại ở %d lần kiểm tra liên tiếp: "+
			"bài có thể đã bị gỡ vì vi phạm (bản quyền, spam…) hoặc bị xoá thủ công. Hãy xem Trạng thái tài khoản của Page.%s",
		ch.Name, ch.ExternalID, snippet(p.Content), p.PublishedAt.Format(time.RFC3339), p.ID, domain.HealthMissingConfirm, link))
}
