package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// Processor manages worker pools consuming from `FAST` and `HEAVY` queues,
// executing post publishing via Output Port `domain.PublisherRegistry`,
// and enforcing rate limiting and exponential backoff retries across platforms.
type Processor struct {
	cfg      *config.Config
	store    database.Store
	redis    *redis.Client
	creds    *credentials.Service
	registry *domain.PublisherRegistry
	notifier *notifier.TelegramNotifier
	logger   *slog.Logger
}

func NewProcessor(
	cfg *config.Config,
	store database.Store,
	redisClient *redis.Client,
	creds *credentials.Service,
	registry *domain.PublisherRegistry,
	notif *notifier.TelegramNotifier,
	logger *slog.Logger,
) *Processor {
	if registry == nil {
		panic("worker.NewProcessor: nil publisher registry")
	}
	return &Processor{
		cfg:      cfg,
		store:    store,
		redis:    redisClient,
		creds:    creds,
		registry: registry,
		notifier: notif,
		logger:   logger,
	}
}

// Start launches worker goroutines for both FAST and HEAVY queues.
func (p *Processor) Start(ctx context.Context, wg *sync.WaitGroup) {
	for i := 1; i <= p.cfg.FastWorkerConcurrency; i++ {
		wg.Add(1)
		workerName := fmt.Sprintf("fast-worker-%d", i)
		go func(name string) {
			defer wg.Done()
			p.workerLoop(ctx, name, domain.QueueTierFast)
		}(workerName)
	}

	for i := 1; i <= p.cfg.HeavyWorkerConcurrency; i++ {
		wg.Add(1)
		workerName := fmt.Sprintf("heavy-worker-%d", i)
		go func(name string) {
			defer wg.Done()
			p.workerLoop(ctx, name, domain.QueueTierHeavy)
		}(workerName)
	}
}

func (p *Processor) workerLoop(ctx context.Context, workerName string, tier string) {
	p.logger.Info("Worker started", "worker", workerName, "tier", tier)
	for {
		select {
		case <-ctx.Done():
			p.logger.Info("Worker stopping", "worker", workerName)
			return
		default:
		}

		job, err := p.redis.DequeuePublishJob(ctx, tier, 2)
		if err != nil {
			if errors.Is(err, redis.ErrQueueEmpty) || errors.Is(err, context.Canceled) {
				continue
			}
			p.logger.Warn("Queue dequeue error", "worker", workerName, "error", err)
			time.Sleep(2 * time.Second)
			continue
		}

		p.logger.Info("Worker picked up job", "worker", workerName, "post_id", job.PostID, "attempt", job.Attempt)
		if job.OrganizationID == "" {
			p.logger.Error("Legacy job missing organization; operator reconciliation required", "post_id", job.PostID)
			continue
		}
		jobCtx := domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: job.OrganizationID})
		if err := p.ProcessPostByID(jobCtx, job.PostID); err != nil {
			p.logger.Warn("Job execution ended with error", "worker", workerName, "post_id", job.PostID, "error", err)
		}
	}
}

// ProcessPostByID executes the end-to-end publishing flow for a post to its target channel:
// 1. Load Post & Channel from database.
// 2. Check channel rate limits on Redis. If > threshold (e.g. 80%), postpone for 5 minutes.
// 3. Get a usable access token, refreshed first when the platform's tokens expire.
// 4. Resolve the platform adapter from `PublisherRegistry` and invoke `Publish`.
// 5. Persist `publish_logs`, update rate limits, and handle retries or Telegram alerts.
func (p *Processor) ProcessPostByID(ctx context.Context, postID string) error {
	post, err := p.store.GetPostByID(ctx, postID)
	if err != nil {
		return fmt.Errorf("load post %s: %w", postID, err)
	}

	if post.IsTerminal() {
		return nil
	}

	channel, err := p.store.GetChannelByID(ctx, post.ChannelID)
	if err != nil {
		return fmt.Errorf("load channel %s: %w", post.ChannelID, err)
	}

	if !channel.IsUsable() {
		errMsg := fmt.Sprintf("channel %s (%s) is inactive or token status is %s", channel.Name, channel.ExternalID, channel.TokenStatus)
		_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, post.RetryCount, nil, domain.PostStatusFailed, 190, errMsg)
		p.notifyFailed(ctx, post, *channel, stageConnection, 1, errChannelDisconnected)
		return errors.New(errMsg)
	}

	// Check rate limit cache on Redis before calling the adapter
	cachedUsage, _ := p.redis.GetChannelRateLimit(ctx, channel.ExternalID)
	if cachedUsage.MaxPercent() >= p.cfg.RateLimitThresholdPercent {
		delayUntil := time.Now().UTC().Add(5 * time.Minute)
		msg := fmt.Sprintf("Throttled: Channel rate-limit usage is %d%% (threshold %d%%), delayed 5m", cachedUsage.MaxPercent(), p.cfg.RateLimitThresholdPercent)
		_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, post.RetryCount, &delayUntil, domain.PostStatusFailed, 32, msg)
		return errors.New(msg)
	}

	publisher, err := p.registry.Get(channel.Platform)
	if err != nil {
		_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, post.RetryCount, nil, domain.PostStatusFailed, 0, err.Error())
		p.notifyFailed(ctx, post, *channel, stageConnection, 1, err)
		return err
	}

	if err := p.store.MarkPostProcessing(ctx, post.ID); err != nil {
		return err
	}

	accessToken, err := p.creds.AccessToken(ctx, channel)
	if err != nil {
		return p.handleCredentialFailure(ctx, post, *channel, err)
	}

	attemptNumber := post.RetryCount + 1
	outcome, pubErr := publisher.Publish(ctx, domain.PublishRequest{
		Channel:     *channel,
		AccessToken: accessToken,
		Post:        post,
	})

	// Record all API execution steps into publish_logs table
	if outcome != nil {
		for _, step := range outcome.Steps {
			logEntry := &domain.PublishLog{
				PostID:         post.ID,
				ChannelID:      channel.ID,
				AttemptNumber:  attemptNumber,
				Action:         step.Action,
				HTTPStatus:     step.HTTPStatus,
				RequestSummary: step.RequestSummary,
				ResponseBody:   step.RawResponse,
				DurationMs:     step.DurationMs,
			}
			var platErr domain.PublisherError
			if errors.As(step.Error, &platErr) {
				logEntry.ErrorCode = platErr.ErrorCode()
				logEntry.ErrorSubcode = platErr.Subcode()
			}
			_ = p.store.InsertPublishLog(ctx, logEntry)
		}

		// Update latest rate limit metrics from the adapter
		if outcome.FinalRateLimit.MaxPercent() > 0 {
			_ = p.redis.SaveChannelRateLimit(ctx, channel.ExternalID, outcome.FinalRateLimit)
			_ = p.store.UpdateChannelRateLimit(ctx, channel.ID, outcome.FinalRateLimit)
		}
	}

	if pubErr == nil && outcome != nil && outcome.ExternalPostID != "" {
		now := time.Now().UTC()
		if err := p.store.MarkPostPublished(ctx, post.ID, outcome.ExternalPostID, now); err != nil {
			return err
		}
		p.logger.Info("Successfully published post to channel",
			"platform", channel.Platform,
			"post_id", post.ID,
			"channel_id", channel.ExternalID,
			"external_post_id", outcome.ExternalPostID,
		)
		posted, failures := p.postComments(ctx, post, *channel, publisher, accessToken, outcome.ExternalPostID, attemptNumber)
		p.notifyPublished(ctx, post, *channel, publisher, outcome.ExternalPostID, posted, failures)
		return nil
	}

	// Handle error classification and exponential backoff retry
	return p.handlePublishFailure(ctx, post, *channel, attemptNumber, outcome, pubErr)
}

// handleCredentialFailure ends an attempt that has no access token to publish with. Nothing was sent to the platform.
func (p *Processor) handleCredentialFailure(ctx context.Context, post *domain.Post, channel domain.Channel, err error) error {
	attempt := post.RetryCount + 1
	if channel.HasRefreshToken() {
		var cancel context.CancelFunc
		ctx, cancel = outliving(ctx)
		defer cancel()
	}
	if errors.Is(err, credentials.ErrCredentialUnavailable) && p.scheduleRetry(ctx, post, attempt, 0, err) {
		return err
	}
	retryCount, tried, code, message := post.RetryCount, 1, 0, err.Error()
	var corrupt *credentials.CorruptError
	switch {
	case errors.As(err, &corrupt):
		message = "token decryption error: " + message
	case errors.Is(err, credentials.ErrChannelDisconnected):
		code = 190
	case errors.Is(err, credentials.ErrCredentialUnavailable):
		retryCount, tried = attempt, attempt
	}
	_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, retryCount, nil, domain.PostStatusFailed, code, message)
	p.notifyFailed(ctx, post, channel, stageConnection, tried, err)
	return err
}

// outliving is a context for recording an outcome after the caller has gone. A refresh does not stop with its caller,
// so without it a worker shutdown at that moment would leave the post PROCESSING, which nothing picks up again.
func outliving(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

// scheduleRetry plans the next attempt with exponential backoff. It reports false when no attempt is left.
func (p *Processor) scheduleRetry(ctx context.Context, post *domain.Post, attempt, code int, cause error) bool {
	if attempt >= post.MaxRetries {
		return false
	}
	backoffDuration := ComputeBackoffDuration(attempt)
	nextRetry := time.Now().UTC().Add(backoffDuration)
	if err := p.store.MarkPostFailedOrRetry(ctx, post.ID, attempt, &nextRetry, domain.PostStatusFailed, code, cause.Error()); err != nil {
		p.logger.Error("Could not record the retry; the post stays PROCESSING", "post_id", post.ID, "attempt", attempt, "error", err)
		return true
	}
	p.logger.Warn("Scheduled post for retry with exponential backoff",
		"post_id", post.ID,
		"attempt", attempt,
		"max_retries", post.MaxRetries,
		"next_retry_in", backoffDuration.String(),
	)
	return true
}

// anyStepSucceeded reports whether the platform accepted part of an attempt, so running it again could post twice.
func anyStepSucceeded(outcome *domain.PublishResult) bool {
	if outcome == nil {
		return false
	}
	for _, s := range outcome.Steps {
		if s.Error == nil {
			return true
		}
	}
	return false
}

func (p *Processor) handlePublishFailure(ctx context.Context, post *domain.Post, channel domain.Channel, attempt int, outcome *domain.PublishResult, pubErr error) error {
	if pubErr == nil {
		pubErr = errors.New("publisher returned empty result without error")
	}

	var platErr domain.PublisherError
	errCode := 0
	isRetryable := false

	if errors.As(pubErr, &platErr) {
		errCode = platErr.ErrorCode()
		isRetryable = platErr.IsRetryable()

		if platErr.IsTokenInvalid() && !channel.HasRefreshToken() {
			now := time.Now().UTC()
			_ = p.store.UpdateChannelTokenStatus(ctx, channel.ID, domain.TokenStatusExpired, now)
		}
	}
	reason := pubErr
	if platErr != nil && platErr.IsTokenInvalid() && channel.HasRefreshToken() {
		// The channel stays connected as long as its refresh token works. A new token now serves the next attempt.
		_, err := p.creds.Renew(ctx, &channel)
		var cancel context.CancelFunc
		ctx, cancel = outliving(ctx)
		defer cancel()
		if errors.Is(err, credentials.ErrChannelDisconnected) {
			_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, attempt, nil, domain.PostStatusFailed, 190, err.Error())
			p.notifyFailed(ctx, post, channel, stageConnection, attempt, err)
			return err
		}
		isRetryable = !anyStepSucceeded(outcome)
		reason = errAccessRefused
	}

	// If retryable error and attempt count has not exceeded max_retries
	if isRetryable && p.scheduleRetry(ctx, post, attempt, errCode, pubErr) {
		return pubErr
	}

	// Permanent Failure -> Mark post FAILED and send Telegram alert
	_ = p.store.MarkPostFailedOrRetry(ctx, post.ID, attempt, nil, domain.PostStatusFailed, errCode, pubErr.Error())
	p.notifyFailed(ctx, post, channel, failedStage(outcome), attempt, reason)
	return pubErr
}

// ComputeBackoffDuration calculates exponential backoff duration:
// Attempt 1 -> 1 minute
// Attempt 2 -> 5 minutes
// Attempt 3+ -> 15 minutes
func ComputeBackoffDuration(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 1 * time.Minute
	case 2:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

// errChannelDisconnected marks a post stopped because its channel has no usable token. Operator text for
// it comes from failureReason, in the platform's own words.
var errChannelDisconnected = errors.New("channel is disconnected")

// errAccessRefused marks a post whose access token the platform refused although the channel is still connected.
var errAccessRefused = errors.New("access token refused")

// commentDelays are the waits before each attempt at one comment: Meta may need a moment before a
// freshly published post (especially video/reel) accepts comments.
var commentDelays = []time.Duration{2 * time.Second, 8 * time.Second, 20 * time.Second}

// postComments posts the post's pending comments in order. It is best effort: the post is already
// PUBLISHED, so a failure is recorded on that comment and never fails or re-publishes the post.
// A comment failing does not stop the following ones (each is judged on its own).
// It returns how many comments were posted and which ones failed.
func (p *Processor) postComments(ctx context.Context, post *domain.Post, channel domain.Channel, publisher domain.PublisherPort, token, externalPostID string, attempt int) (int, []commentFailure) {
	comments, err := p.store.ListPostComments(ctx, post.ID)
	if err != nil {
		p.logger.Error("cannot load post comments", "post_id", post.ID, "error", err)
		return 0, []commentFailure{{err: err}}
	}
	commenter, supported := publisher.(domain.CommenterPort)
	posted, failures := 0, []commentFailure{}
	for _, c := range comments {
		if c.Status == domain.CommentPosted {
			continue
		}
		err := fmt.Errorf("platform %s does not support comments", channel.Platform)
		if supported {
			err = p.postOneComment(ctx, post, channel, commenter, token, externalPostID, c, attempt, commentDelays)
		} else {
			p.recordComment(ctx, post.ID, c.ID, domain.CommentFailed, "", err.Error())
		}
		if err == nil {
			posted++
			continue
		}
		failures = append(failures, commentFailure{position: c.Position, err: err})
	}
	return posted, failures
}

// ErrCommentsNotRetryable is returned by RetryFailedComments when the post is not published yet.
var ErrCommentsNotRetryable = errors.New("comments can only be retried on a published post")

// RetryFailedComments posts the FAILED comments of a published post again, one attempt each (a person
// is waiting on the result). It never touches the post itself. It returns how many comments it tried.
func (p *Processor) RetryFailedComments(ctx context.Context, postID string) (int, error) {
	post, err := p.store.GetPostByID(ctx, postID)
	if err != nil {
		return 0, fmt.Errorf("load post %s: %w", postID, err)
	}
	if post.Status != domain.PostStatusPublished || post.ExternalPostID == "" {
		return 0, ErrCommentsNotRetryable
	}
	comments, err := p.store.ListPostComments(ctx, post.ID)
	if err != nil {
		return 0, err
	}
	failed := make([]domain.PostComment, 0, len(comments))
	for _, c := range comments {
		if c.Status == domain.CommentFailed {
			failed = append(failed, c)
		}
	}
	if len(failed) == 0 {
		return 0, nil
	}
	channel, err := p.store.GetChannelByID(ctx, post.ChannelID)
	if err != nil {
		return 0, fmt.Errorf("load channel %s: %w", post.ChannelID, err)
	}
	if !channel.IsUsable() {
		return 0, fmt.Errorf("channel %s is inactive or its token status is %s; reconnect the Page first", channel.Name, channel.TokenStatus)
	}
	publisher, err := p.registry.Get(channel.Platform)
	if err != nil {
		return 0, err
	}
	commenter, ok := publisher.(domain.CommenterPort)
	if !ok {
		return 0, fmt.Errorf("platform %s does not support comments", channel.Platform)
	}
	token, err := p.creds.AccessToken(ctx, channel)
	var corrupt *credentials.CorruptError
	if errors.As(err, &corrupt) {
		return 0, errors.New("token decryption error")
	}
	if err != nil {
		return 0, err
	}
	tried := 0
	for _, c := range failed {
		claimed, err := p.store.ClaimFailedComment(ctx, c.ID)
		if err != nil {
			return tried, err
		}
		if !claimed {
			continue // posted or claimed by a concurrent retry meanwhile
		}
		tried++
		_ = p.postOneComment(ctx, post, *channel, commenter, token, post.ExternalPostID, c, post.RetryCount+1, []time.Duration{0})
	}
	return tried, nil
}

func (p *Processor) recordComment(ctx context.Context, postID, commentID, status, externalID, msg string) {
	if err := p.store.SetPostCommentResult(ctx, commentID, status, externalID, msg); err != nil {
		p.logger.Error("comment outcome not saved", "post_id", postID, "comment_id", commentID, "status", status, "error", err)
	}
}

func (p *Processor) postOneComment(ctx context.Context, post *domain.Post, channel domain.Channel, commenter domain.CommenterPort, token, externalPostID string, c domain.PostComment, attempt int, delays []time.Duration) error {
	var lastErr error
attempts:
	for _, delay := range delays {
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
			break attempts
		case <-time.After(delay):
		}
		res, err := commenter.Comment(ctx, domain.CommentRequest{Channel: channel, AccessToken: token, ExternalObjectID: externalPostID, Message: c.Content, PhotoURL: commentPhotoURL(c)})
		var platErr domain.PublisherError
		isPlatErr := errors.As(err, &platErr)
		if res != nil {
			logEntry := &domain.PublishLog{
				PostID: post.ID, ChannelID: channel.ID, AttemptNumber: attempt, Action: res.Step.Action,
				HTTPStatus: res.Step.HTTPStatus, RequestSummary: res.Step.RequestSummary,
				ResponseBody: res.Step.RawResponse, DurationMs: res.Step.DurationMs,
			}
			if isPlatErr {
				logEntry.ErrorCode, logEntry.ErrorSubcode = platErr.ErrorCode(), platErr.Subcode()
			}
			_ = p.store.InsertPublishLog(ctx, logEntry)
		}
		if err == nil && res != nil && res.CommentID != "" {
			p.recordComment(ctx, post.ID, c.ID, domain.CommentPosted, res.CommentID, "")
			return nil
		}
		lastErr = err
		if isPlatErr && !platErr.IsRetryable() {
			break // permanent (e.g. missing pages_manage_engagement): retrying cannot help
		}
	}
	if lastErr == nil {
		lastErr = errors.New("comment failed")
	}
	p.recordComment(ctx, post.ID, c.ID, domain.CommentFailed, "", lastErr.Error())
	p.logger.Warn("comment failed; post stays published", "post_id", post.ID, "comment_id", c.ID, "error", lastErr)
	return lastErr
}

// commentPhotoURL is the public URL of the comment's image attachment (Facebook takes one per comment).
func commentPhotoURL(c domain.PostComment) string {
	for _, a := range c.Attachments {
		if strings.HasPrefix(strings.ToLower(a.MimeType), "image/") && a.URL != "" {
			return a.URL
		}
	}
	return ""
}
