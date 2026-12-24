package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// run is one attempt to publish a post, held by this process.
type run struct {
	id      string // the run id while the post is PROCESSING
	next    string // the id its outcome writes; made once, so a repeated write recognises itself
	post    *domain.Post
	channel domain.Channel
	attempt int // the number of this attempt, from 1
}

// alert is what the operators are told when a run ends without a published post.
type alert int

const (
	alertNone alert = iota
	alertFailed
	alertUnknown
)

// ending is how a run ends without a published post.
type ending struct {
	store  domain.RunFailure
	err    error // for the caller
	alert  alert
	stage  string // of alertFailed
	tried  int    // of alertFailed
	reason error  // of alertFailed; of alertUnknown: errInterrupted or nil
}

var (
	// errChannelDisconnected marks a post stopped because its channel has no usable token. Operator text for it comes
	// from failureReason, in the platform's own words.
	errChannelDisconnected = errors.New("channel is disconnected")
	// errAccessRefused marks a post whose access token the platform refused although the channel is still connected.
	errAccessRefused = errors.New("access token refused")
	// errThrottled marks a post that has no attempt left while its channel is over the platform's limit.
	errThrottled = errors.New("channel is over its limit")
	// errInterrupted marks a run that was cut before the platform answered.
	errInterrupted = errors.New("run interrupted")
	errEmptyResult = errors.New("publisher returned empty result without error")
)

const throttleDelay = 5 * time.Minute

// outliving is a context for recording an outcome after the run has been cut or its caller has gone.
func (p *Processor) outliving(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), p.limits.Outcome)
}

// persist repeats a write until it is done, refused, without a post, or ctx ends.
func persist(ctx context.Context, write func(context.Context) error) error {
	for delay := 50 * time.Millisecond; ; delay = min(2*delay, 2*time.Second) {
		err := write(ctx)
		if err == nil || errors.Is(err, domain.ErrRunConflict) || errors.Is(err, domain.ErrPostNotFound) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
	}
}

// publish runs the post once, from the run it is queued in to a stored outcome. ctx ends only when the process has to
// stop. domain.ErrRunConflict means that the post was started or changed by someone else.
func (p *Processor) publish(ctx context.Context, queued *domain.Post) error {
	// Before the start, so that a post whose channel cannot be read stays QUEUED instead of being cut.
	channel, err := p.store.GetChannelByID(ctx, queued.ChannelID)
	if err != nil {
		return fmt.Errorf("load channel %s: %w", queued.ChannelID, err)
	}
	r := &run{id: domain.NewRunID(), next: domain.NewRunID(), channel: *channel}
	alive := time.Now()
	starting, cancel := p.outliving(ctx)
	defer cancel()
	if err := persist(starting, func(ctx context.Context) (err error) {
		r.post, err = p.store.StartPost(ctx, queued.ID, queued.PublishRun, r.id)
		return err
	}); err != nil {
		return err
	}
	r.attempt = r.post.RetryCount + 1

	running, cut := context.WithCancel(ctx)
	defer cut()
	stopRenewing := p.renew(running, r, alive, cut)
	defer stopRenewing()

	publisher, token, end := p.prepare(running, r)
	if end == nil {
		var outcome *domain.PublishResult
		pubErr := running.Err()
		if pubErr == nil {
			outcome, pubErr = publisher.Publish(running, domain.PublishRequest{Channel: r.channel, AccessToken: token, Post: r.post})
		}
		p.recordSteps(ctx, r, outcome)
		if outcome != nil && outcome.ExternalPostID != "" {
			stopRenewing()
			return p.published(ctx, r, publisher, token, outcome.ExternalPostID)
		}
		end = p.judge(running, r, outcome, pubErr)
	}
	stopRenewing()
	return p.fail(ctx, r, end)
}

// renew writes the sign of life of a run until stop is called. It ends the run when the post is no longer its own, or
// when no renewal has succeeded for Limits.GiveUp, also if one hangs. alive is a moment before the start was written.
func (p *Processor) renew(ctx context.Context, r *run, alive time.Time, cut context.CancelFunc) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		type answer struct {
			sent time.Time
			err  error
		}
		answers := make(chan answer, 1)
		tick := time.NewTicker(p.limits.Renew)
		defer tick.Stop()
		giveUp := time.NewTimer(time.Until(alive.Add(p.limits.GiveUp)))
		defer giveUp.Stop()
		waiting := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if waiting {
					continue
				}
				waiting = true
				go func() {
					sent := time.Now()
					answers <- answer{sent, p.store.RenewRun(ctx, r.post.ID, r.id)}
				}()
			case a := <-answers:
				waiting = false
				switch {
				case a.err == nil:
					giveUp.Reset(time.Until(a.sent.Add(p.limits.GiveUp)))
				case ctx.Err() != nil:
					return
				case errors.Is(a.err, domain.ErrRunConflict):
					p.logger.Warn("The post is no longer held by this run; the run is cut", "post_id", r.post.ID)
					cut()
					return
				default:
					p.logger.Warn("Sign of life not stored", "post_id", r.post.ID, "error", a.err)
				}
			case <-giveUp.C:
				p.logger.Error("No sign of life could be stored; the run is cut", "post_id", r.post.ID)
				cut()
				return
			}
		}
	}()
	return cancel
}

// prepare checks the channel and gets what a publish needs. A non-nil ending means that nothing may be sent.
func (p *Processor) prepare(ctx context.Context, r *run) (domain.PublisherPort, string, *ending) {
	blocked := func(code int, message string, reason error) *ending {
		return &ending{store: domain.RunFailure{RetryCount: r.post.RetryCount, Code: code, Message: message},
			err: errors.New(message), alert: alertFailed, stage: stageConnection, tried: 1, reason: reason}
	}
	if !r.channel.IsUsable() {
		return nil, "", blocked(190, fmt.Sprintf("channel %s (%s) is inactive or token status is %s", r.channel.Name, r.channel.ExternalID, r.channel.TokenStatus), errChannelDisconnected)
	}
	usage, _ := p.redis.GetChannelRateLimit(ctx, r.channel.ExternalID)
	if usage.MaxPercent() >= p.cfg.RateLimitThresholdPercent {
		end := blocked(32, fmt.Sprintf("Throttled: Channel rate-limit usage is %d%% (threshold %d%%), delayed 5m", usage.MaxPercent(), p.cfg.RateLimitThresholdPercent), errThrottled)
		if r.post.RetryCount < r.post.MaxRetries && !r.post.MayBePublic() {
			next := time.Now().UTC().Add(throttleDelay)
			end.store.NextRetryAt, end.alert = &next, alertNone
		} else {
			end.tried = max(1, r.post.RetryCount) // the due scan would never take the post again
		}
		return nil, "", end
	}
	publisher, err := p.registry.Get(r.channel.Platform)
	if err != nil {
		end := blocked(0, err.Error(), err)
		end.err = err
		return nil, "", end
	}
	token, err := p.creds.AccessToken(ctx, &r.channel)
	if err != nil {
		return nil, "", p.withoutCredential(r, err)
	}
	return publisher, token, nil
}

// withoutCredential ends an attempt that has no access token to publish with. Nothing was sent to the platform.
func (p *Processor) withoutCredential(r *run, err error) *ending {
	end := &ending{store: domain.RunFailure{RetryCount: r.post.RetryCount, Message: err.Error()},
		err: err, alert: alertFailed, stage: stageConnection, tried: 1, reason: err}
	var corrupt *credentials.CorruptError
	switch {
	case errors.As(err, &corrupt):
		end.store.Message = "token decryption error: " + err.Error()
	case errors.Is(err, credentials.ErrChannelDisconnected):
		end.store.Code = 190
	case errors.Is(err, credentials.ErrCredentialUnavailable):
		end.store.RetryCount, end.tried = r.attempt, r.attempt
		p.planRetry(r, end)
	}
	return end
}

// planRetry turns a final ending into a planned retry if an attempt is left. A post that may be public is never sent
// again without a person's decision.
func (p *Processor) planRetry(r *run, end *ending) {
	if r.attempt >= r.post.MaxRetries || r.post.MayBePublic() {
		return
	}
	backoff := ComputeBackoffDuration(r.attempt)
	next := time.Now().UTC().Add(backoff)
	end.store.NextRetryAt, end.alert = &next, alertNone
	p.logger.Warn("Scheduled post for retry with exponential backoff",
		"post_id", r.post.ID, "attempt", r.attempt, "max_retries", r.post.MaxRetries, "next_retry_in", backoff.String())
}

// recordSteps stores the calls of an attempt and what the platform said about its limits.
func (p *Processor) recordSteps(ctx context.Context, r *run, outcome *domain.PublishResult) {
	if outcome == nil {
		return
	}
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	for _, step := range outcome.Steps {
		entry := &domain.PublishLog{PostID: r.post.ID, ChannelID: r.channel.ID, AttemptNumber: r.attempt, Action: step.Action,
			HTTPStatus: step.HTTPStatus, RequestSummary: step.RequestSummary, ResponseBody: step.RawResponse, DurationMs: step.DurationMs}
		var platErr domain.PublisherError
		if errors.As(step.Error, &platErr) {
			entry.ErrorCode, entry.ErrorSubcode = platErr.ErrorCode(), platErr.Subcode()
		}
		_ = p.store.InsertPublishLog(ctx, entry)
	}
	if outcome.FinalRateLimit.MaxPercent() > 0 {
		_ = p.redis.SaveChannelRateLimit(ctx, r.channel.ExternalID, outcome.FinalRateLimit)
		_ = p.store.UpdateChannelRateLimit(ctx, r.channel.ID, outcome.FinalRateLimit)
	}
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

// judge decides how an attempt without a published post ends. running is the context of the run: when it has ended, the
// attempt was cut and did not fail by itself.
func (p *Processor) judge(running context.Context, r *run, outcome *domain.PublishResult, err error) *ending {
	if err == nil {
		err = errEmptyResult
	}
	end := &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: err.Error()},
		err: err, alert: alertFailed, stage: failedStage(outcome), tried: r.attempt, reason: err}
	var platErr domain.PublisherError
	switch {
	case errors.Is(err, domain.ErrOutcomeUnknown):
		return unknown(running, r, err)
	case errors.As(err, &platErr):
		return p.refused(running, r, outcome, platErr, end)
	case outcome == nil || len(outcome.Steps) == 0 || domain.IsNothingPublic(err):
		if running.Err() != nil {
			p.planRetry(r, end)
		}
		return end
	default:
		return unknown(running, r, err)
	}
}

// unknown ends an attempt after which the post may be public: it is not sent again without a person's decision.
func unknown(running context.Context, r *run, err error) *ending {
	end := &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: "outcome unknown: " + err.Error(), OutcomeUnknown: true}, err: err, alert: alertUnknown}
	if running.Err() != nil {
		end.reason = errInterrupted
	}
	return end
}

// refused ends an attempt the platform has answered with an error.
func (p *Processor) refused(running context.Context, r *run, outcome *domain.PublishResult, platErr domain.PublisherError, end *ending) *ending {
	end.store.Code = platErr.ErrorCode()
	retryable := platErr.IsRetryable()
	if platErr.IsTokenInvalid() && r.channel.HasRefreshToken() {
		// The channel stays connected as long as its refresh token works. A new token now serves the next attempt.
		if _, err := p.creds.Renew(running, &r.channel); errors.Is(err, credentials.ErrChannelDisconnected) {
			end.store.Code, end.store.Message = 190, err.Error()
			end.err, end.stage, end.reason = err, stageConnection, err
			return end
		}
		retryable = !anyStepSucceeded(outcome)
		end.reason = errAccessRefused
	} else if platErr.IsTokenInvalid() {
		ctx, cancel := p.outliving(running)
		defer cancel()
		_ = p.store.UpdateChannelTokenStatus(ctx, r.channel.ID, domain.TokenStatusExpired, time.Now().UTC())
	}
	if retryable {
		p.planRetry(r, end)
	}
	return end
}

// fail stores an ending and tells the operators. When it cannot be stored the post stays PROCESSING, and recovery ends
// it with its own alert.
func (p *Processor) fail(ctx context.Context, r *run, end *ending) error {
	end.store.NewRun = r.next
	storing, cancel := p.outliving(ctx)
	defer cancel()
	err := persist(storing, func(ctx context.Context) error {
		return p.store.MarkPostFailedOrRetry(ctx, r.post.ID, r.id, end.store)
	})
	if errors.Is(err, domain.ErrRunConflict) {
		p.logger.Warn("The post has moved on; the failure of this run is ignored", "post_id", r.post.ID, "error", end.err)
		return err
	}
	if err != nil {
		p.logger.Error("Could not store how the run ended; recovery will end it", "post_id", r.post.ID, "outcome", end.store.Message, "error", err)
		return end.err
	}
	telling, cancel := p.outliving(ctx)
	defer cancel()
	switch end.alert {
	case alertFailed:
		p.notifyFailed(telling, r.post, r.channel, end.stage, end.tried, end.reason)
	case alertUnknown:
		p.notifyUnknown(telling, r.post, r.channel, end.reason)
	}
	return end.err
}

// published stores a post that is on the platform, posts its comments and tells the operators, once.
func (p *Processor) published(ctx context.Context, r *run, publisher domain.PublisherPort, token, externalPostID string) error {
	pub := domain.Publication{Run: r.id, NewRun: r.next, ExternalPostID: externalPostID, PublishedAt: time.Now().UTC()}
	storing, cancel := p.outliving(ctx)
	defer cancel()
	var rec, lost domain.PublishRecord // lost: of a try that may have been stored
	err := persist(storing, func(ctx context.Context) (err error) {
		if rec, err = p.store.MarkPostPublished(ctx, r.post.ID, pub); err != nil && rec.Changed {
			lost = rec
		}
		return err
	})
	if rec.Repeated && lost.Changed {
		rec.Held = lost.Held
	}
	if err != nil {
		p.logger.Error("The post is on the platform but could not be stored as PUBLISHED", "post_id", r.post.ID, "external_post_id", externalPostID, "error", err)
		return err
	}
	if rec.ExternalPostID != externalPostID {
		p.logger.Error("The post is on the platform twice", "post_id", r.post.ID, "stored_external_post_id", rec.ExternalPostID, "external_post_id", externalPostID)
	}
	if !rec.Changed {
		return nil
	}
	p.logger.Info("Successfully published post to channel",
		"platform", r.channel.Platform, "post_id", r.post.ID, "channel_id", r.channel.ExternalID, "external_post_id", externalPostID)
	var posted int
	var failures []commentFailure
	if rec.Held {
		posted, failures = p.postComments(ctx, r.post, r.channel, publisher, token, externalPostID, r.attempt)
	} else {
		// Someone cancelled, edited or resent the post meanwhile: a person decides about its comments.
		failures = p.refuseComments(ctx, r.post)
	}
	telling, cancel := p.outliving(ctx)
	defer cancel()
	p.notifyPublished(telling, r.post, r.channel, publisher, externalPostID, posted, failures)
	return nil
}
