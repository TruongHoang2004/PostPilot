package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// Scheduler is responsible for:
// 1. Periodically scanning due posts (`SCHEDULED` or `FAILED` + `next_retry_at <= NOW()`).
// 2. Enqueuing jobs into Redis Queues (`FAST` or `HEAVY`).
// 3. Periodically verifying token health for all active Channels via `domain.PublisherRegistry`.
// 4. Periodically collecting Page health statistics (HealthCollector).
type Scheduler struct {
	cfg      *config.Config
	store    database.Store
	redis    *redis.Client
	creds    *credentials.Service
	registry *domain.PublisherRegistry
	notifier *notifier.TelegramNotifier
	logger   *slog.Logger
}

func NewScheduler(
	cfg *config.Config,
	store database.Store,
	redisClient *redis.Client,
	creds *credentials.Service,
	registry *domain.PublisherRegistry,
	notif *notifier.TelegramNotifier,
	logger *slog.Logger,
) *Scheduler {
	if registry == nil {
		panic("worker.NewScheduler: nil publisher registry")
	}
	return &Scheduler{
		cfg:      cfg,
		store:    store,
		redis:    redisClient,
		creds:    creds,
		registry: registry,
		notifier: notif,
		logger:   logger,
	}
}

// Start launches the background loops for due post scanning and token health checks.
func (s *Scheduler) Start(ctx context.Context) {
	go s.runDuePostScanner(ctx)
	go s.runTokenHealthChecker(ctx)
	go s.runPageHealthCollector(ctx)
}

// HealthCollector returns a Page health collector over the scheduler's adapter registry.
func (s *Scheduler) HealthCollector() *HealthCollector {
	return NewHealthCollector(s.store, s.creds, s.registry, s.notifier, s.cfg.FrontendURL, s.logger)
}

func (s *Scheduler) runPageHealthCollector(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.HealthCheckInterval)
	defer ticker.Stop()

	s.logger.Info("Page Health Collector started", "interval", s.cfg.HealthCheckInterval.String())
	// First run shortly after startup so a fresh deploy has data without waiting a full interval.
	select {
	case <-ctx.Done():
		return
	case <-time.After(time.Minute):
		s.HealthCollector().CollectAll(ctx)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.HealthCollector().CollectAll(ctx)
		}
	}
}

func (s *Scheduler) runDuePostScanner(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.SchedulerInterval)
	defer ticker.Stop()

	s.logger.Info("Post Scheduler started", "interval", s.cfg.SchedulerInterval.String())
	// Perform immediate scan upon startup
	s.ScanAndEnqueueDuePosts(ctx)

	for {
		select {
		case <-ctx.Done():
			s.logger.Info("Post Scheduler stopping")
			return
		case <-ticker.C:
			s.ScanAndEnqueueDuePosts(ctx)
		}
	}
}

// ScanAndEnqueueDuePosts executes a single polling cycle claiming due posts and enqueuing them into Redis.
func (s *Scheduler) ScanAndEnqueueDuePosts(ctx context.Context) int {
	orgs, err := s.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		s.logger.Error("Cannot list workspaces", "error", err)
		return 0
	}
	total := 0
	for _, org := range orgs {
		scoped := domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID})
		total += s.scanOrganization(scoped)
	}
	return total
}
func (s *Scheduler) scanOrganization(ctx context.Context) int {
	now := time.Now().UTC()
	claimedPosts, err := s.store.ClaimDuePosts(ctx, now, 50)
	if err != nil {
		s.logger.Error("Failed to claim due posts", "error", err)
		return 0
	}

	ctx = context.WithoutCancel(ctx) // a claimed post needs its job also when the process is stopping
	enqueued := 0
	for _, p := range claimedPosts {
		payload := p.Job(now)
		if err := s.redis.EnqueuePublishJob(ctx, payload); err != nil {
			s.logger.Error("Failed to enqueue job to Redis, reverting post to retry", "post_id", p.ID, "error", err)
			retryAt := now.Add(30 * time.Second)
			if err := s.store.MarkPostFailedOrRetry(ctx, p.ID, p.PublishRun, domain.RunFailure{RetryCount: p.RetryCount, NextRetryAt: &retryAt, Message: "redis enqueue error: " + err.Error()}); err != nil {
				s.logger.Error("Post stays QUEUED; recovery will push its job", "post_id", p.ID, "error", err)
			}
			continue
		}
		enqueued++
		s.logger.Info("Enqueued scheduled post", "post_id", p.ID, "queue_tier", p.QueueTier, "attempt", payload.Attempt)
	}
	return enqueued
}

func (s *Scheduler) runTokenHealthChecker(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.TokenCheckInterval)
	defer ticker.Stop()

	s.logger.Info("Token Health Checker started", "interval", s.cfg.TokenCheckInterval.String())
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.CheckAllChannelTokens(ctx)
		}
	}
}

// CheckAllChannelTokens verifies token health for all active channels on their respective platforms.
func (s *Scheduler) CheckAllChannelTokens(ctx context.Context) {
	orgs, err := s.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		return
	}
	for _, org := range orgs {
		s.checkOrganizationTokens(domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID}))
	}
}
func (s *Scheduler) checkOrganizationTokens(ctx context.Context) {
	channels, err := s.store.ListChannels(ctx)
	if err != nil {
		s.logger.Error("Token health check failed to list channels", "error", err)
		return
	}

	now := time.Now().UTC()
	for _, channel := range channels {
		if !channel.IsActive {
			continue
		}

		publisher, err := s.registry.Get(channel.Platform)
		if err != nil {
			continue
		}

		rawToken, err := s.creds.AccessToken(ctx, &channel)
		if err == nil && channel.HasRefreshToken() {
			health, verifyErr := s.creds.Verify(ctx, &channel, publisher, rawToken)
			if err = verifyErr; err == nil {
				_ = s.store.MarkChannelTokenChecked(ctx, channel.ID, now)
				if name := health.AccountName; name != "" && name != channel.Name {
					if err := s.store.RenameChannel(ctx, channel.ID, name); err != nil {
						s.logger.Warn("New name of a channel not stored", "channel_id", channel.ID, "error", err)
					}
				}
				continue
			}
		}
		var corrupt *credentials.CorruptError
		switch {
		case err == nil:
		case errors.As(err, &corrupt):
			s.logger.Error("Failed to decrypt channel token during health check", "channel_id", channel.ExternalID, "error", err)
			continue
		case errors.Is(err, credentials.ErrChannelDisconnected):
			_ = s.store.MarkChannelTokenChecked(ctx, channel.ID, now)
			s.alertDisconnected(ctx, channel, publisher.Describe(), err)
			continue
		case errors.Is(err, credentials.ErrCredentialUnavailable):
			s.logger.Warn("Channel token not checked this round", "channel_id", channel.ID, "platform", channel.Platform, "error", err)
			continue
		default:
			s.logger.Error("Channel token cannot be checked", "channel_id", channel.ID, "platform", channel.Platform, "error", err)
			continue
		}

		health, err := publisher.VerifyToken(ctx, rawToken)
		if err != nil || health == nil || !health.IsValid {
			_ = s.store.UpdateChannelTokenStatus(ctx, channel.ID, domain.TokenStatusExpired, now)
			s.alertDisconnected(ctx, channel, publisher.Describe(), nil)
			continue
		}

		_ = s.store.UpdateChannelTokenStatus(ctx, channel.ID, domain.TokenStatusActive, now)
	}
}

func (s *Scheduler) alertDisconnected(ctx context.Context, channel domain.Channel, desc domain.PlatformDescriptor, reason error) {
	_ = s.notifier.Send(ctx, disconnectedMessage(s.cfg.FrontendURL, channel, desc, reason))
}

// connectionNote names the platform account whose access a Page depends on, so an alert says who has to reconnect.
func connectionNote(c domain.Channel) string {
	if c.ConnectedAccountName == "" {
		return ""
	}
	return fmt.Sprintf("\nKết nối qua: %s", c.ConnectedAccountName)
}
