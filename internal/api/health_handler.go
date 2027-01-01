package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// healthRefreshCooldown stops repeated manual refreshes from spending the Page's Graph API quota.
const healthRefreshCooldown = 2 * time.Minute

// healthPostPages bounds how many post listings one report reads (domain.MaxPostQueryLimit each).
const healthPostPages = 6

// handleGetChannelHealth returns the statistics and health report of one Page.
// Query: tz = IANA time zone for day buckets (default UTC).
func (s *Server) handleGetChannelHealth(w http.ResponseWriter, r *http.Request) {
	channelID := r.PathValue("id")
	if !s.requireChannelRole(w, r, channelID, domain.CanViewChannel, "insufficient permissions to view this channel") {
		return
	}
	channel, err := s.store.GetChannelByID(r.Context(), channelID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "channel not found"})
		return
	}
	report, err := s.buildChannelHealth(r.Context(), channel, healthLocation(r))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": channel, "report": report})
}

// handleRefreshChannelHealth reads the Page's numbers from the platform now, then returns the report.
func (s *Server) handleRefreshChannelHealth(w http.ResponseWriter, r *http.Request) {
	channelID := r.PathValue("id")
	if !s.requireChannelRole(w, r, channelID, domain.CanViewChannel, "insufficient permissions to view this channel") {
		return
	}
	ctx := r.Context()
	channel, err := s.store.GetChannelByID(ctx, channelID)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "channel not found"})
		return
	}
	loc := healthLocation(r)
	before, err := s.buildChannelHealth(ctx, channel, loc)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if last := before.LastCollectedAt; last != nil && time.Since(*last) < healthRefreshCooldown {
		writeJSON(w, http.StatusOK, map[string]any{"channel": channel, "report": before, "skipped": "collected less than 2 minutes ago"})
		return
	}

	collectCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	collector := worker.NewHealthCollector(s.store, s.creds, s.registry, s.notifier, s.cfg.FrontendURL, s.logger)
	result, err := collector.CollectChannel(collectCtx, *channel)
	switch {
	case errors.Is(err, worker.ErrHealthChannelUnusable):
		writeJSON(w, http.StatusConflict, map[string]any{"error": "Page đang tắt hoặc token không còn hợp lệ; hãy kết nối lại Facebook."})
		return
	case errors.Is(err, worker.ErrHealthUnsupported):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Nền tảng này chưa hỗ trợ đọc số liệu."})
		return
	case err != nil:
		s.logger.Warn("Manual page health refresh failed", "channel_id", channel.ID, "error", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "Không đọc được số liệu từ Facebook: " + err.Error()})
		return
	}
	report, err := s.buildChannelHealth(ctx, channel, loc)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"channel": channel, "report": report, "collect": result})
}

func healthLocation(r *http.Request) *time.Location {
	if tz := r.URL.Query().Get("tz"); tz != "" {
		if loc, err := time.LoadLocation(tz); err == nil {
			return loc
		}
	}
	return time.UTC
}

// buildChannelHealth gathers a Page's posts, the posts of the workspace's other visible channels on the same platform (for
// shared content), stored statistics and connections, and evaluates them.
func (s *Server) buildChannelHealth(ctx context.Context, channel *domain.Channel, loc *time.Location) (domain.PageHealthReport, error) {
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -(domain.HealthHistoryDays + 1))
	to := now.AddDate(0, 0, domain.HealthUpcomingDays+2)
	statuses := []string{domain.PostStatusPublished, domain.PostStatusFailed, domain.PostStatusScheduled,
		domain.PostStatusQueued, domain.PostStatusProcessing, domain.PostStatusAwaitingPlatform}

	var all []domain.Post
	for page := 0; page < healthPostPages; page++ {
		batch, err := s.store.QueryPosts(ctx, domain.PostQuery{Statuses: statuses, From: &from, To: &to,
			Limit: domain.MaxPostQueryLimit, Offset: page * domain.MaxPostQueryLimit})
		if err != nil {
			return domain.PageHealthReport{}, err
		}
		all = append(all, batch...)
		if len(batch) < domain.MaxPostQueryLimit {
			break
		}
	}

	channels, err := s.store.ListChannels(ctx)
	if err != nil {
		return domain.PageHealthReport{}, err
	}
	names := map[string]string{}
	visible := map[string]bool{channel.ID: true}
	onAccount := 0
	for _, c := range channels {
		names[c.ID] = c.Name
		if role, ok := s.resolveChannelPermission(ctx, c.ID); ok && domain.CanViewChannel(role) && c.Platform == channel.Platform {
			visible[c.ID] = true
		}
		if c.IsActive && channel.ConnectedAccountID != "" && c.ConnectedAccountID == channel.ConnectedAccountID {
			onAccount++
		}
	}

	var own, others []domain.Post
	var publishedIDs []string
	for _, p := range all {
		switch {
		case p.ChannelID == channel.ID:
			own = append(own, p)
			if p.Status == domain.PostStatusPublished {
				publishedIDs = append(publishedIDs, p.ID)
			}
		case visible[p.ChannelID]:
			others = append(others, p)
		}
	}
	stats, err := s.store.ListPostStats(ctx, publishedIDs)
	if err != nil {
		return domain.PageHealthReport{}, err
	}
	daily, err := s.store.ListChannelDailyStats(ctx, channel.ID, from)
	if err != nil {
		return domain.PageHealthReport{}, err
	}
	return domain.EvaluatePageHealth(domain.PageHealthInput{
		Channel: *channel, Posts: own, OtherPosts: others, ChannelNames: names, Stats: stats, Daily: daily,
		PagesOnAccount: onAccount, Now: now, Location: loc,
	}), nil
}
