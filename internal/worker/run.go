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

	entered bool                 // it may ask a platform with limits to start one, see held
	started bool                 // this run has started the publication, instead of going on with one
	handle  domain.PublishHandle // what is stored of the open publication; empty: none
	moved   bool                 // the publication goes on: this run has changed it, or the platform works on it after all
	anew    bool                 // the stored publication is to be given up right before another one starts
	onlyAsk bool                 // a person has it asked about a publication that nobody could confirm, and wants nothing sent
	unsaved bool                 // the last SaveHandle failed
	secrets secrets
}

// alert is what the operators are told when a run ends without a published post.
type alert int

const (
	alertNone alert = iota
	alertFailed
	alertUnknown
	alertWaiting // the platform does not take the post for a longer time
)

// ending is how a run ends without a published post.
type ending struct {
	store  domain.RunFailure
	err    error // for the caller
	alert  alert
	stage  string // of alertFailed
	tried  int    // of alertFailed
	reason error  // of alertFailed; of alertUnknown: errInterrupted, errNotConfirmed, errNotPosted or nil

	// The publication stays open at the platform, which can be asked about it later: store ends a run, a poll asks again.
	open       bool
	pending    bool  // open, and the platform has everything: the run ends in AWAITING_PLATFORM
	handedOver bool  // pending, and it is the turn of the owner of the account
	refused    bool  // open, but the platform refuses to go on with it or to say more, and would again
	lost       error // open, but this call has found the channel disconnected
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

// errNotRecorded is what the caller learns when an outcome could not be stored. The cause is logged.
var errNotRecorded = errors.New("the result of publishing could not be recorded")

// publish runs the post once, from the run it is queued in to a stored outcome. ctx ends only when the process has to
// stop. anew: if the platform still does not confirm a publication that a person may give up, another one is started.
// domain.ErrRunConflict means that the post was started or changed by someone else, ErrNotStarted that it is still QUEUED.
func (p *Processor) publish(ctx context.Context, queued *domain.Post, anew bool) error {
	// Before the start, so that a post whose channel cannot be read stays QUEUED instead of being cut.
	channel, err := p.store.GetChannelByID(ctx, queued.ChannelID)
	if err != nil {
		return fmt.Errorf("%w: load channel %s: %w", ErrNotStarted, queued.ChannelID, err)
	}
	r := &run{id: domain.NewRunID(), next: domain.NewRunID(), channel: *channel}
	alive := time.Now()
	starting, cancel := p.outliving(ctx)
	defer cancel()
	if err := persist(starting, func(ctx context.Context) (err error) {
		r.post, err = p.store.StartPost(ctx, queued.ID, queued.PublishRun, r.id)
		return err
	}); errors.Is(err, domain.ErrRunConflict) || errors.Is(err, domain.ErrPostNotFound) {
		return err
	} else if err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	r.attempt = r.post.RetryCount + 1
	r.onlyAsk = r.stuck() && !anew

	running, cut := context.WithCancel(ctx)
	defer cut()
	stopRenewing := p.renew(running, r, alive, cut)
	defer stopRenewing()

	end, err := p.attempt(ctx, running, r, stopRenewing)
	if end != nil && end.pending && !r.post.WaitedOut() {
		r.moved = true // if the platform had refused to go on with it, it works on it after all
	}
	if anew && end != nil && end.answered() && r.stuck() && running.Err() == nil {
		r.handle, r.anew = nil, true
		end, err = p.attempt(ctx, running, r, stopRenewing)
	}
	if end == nil {
		return err
	}
	stopRenewing()
	switch {
	case r.stuck() && !end.store.DropHandle:
		learntNothing(r, end)
	case end.pending:
		err := p.await(ctx, r)
		p.takesAgain(ctx, r)
		return err
	case r.stuck() && !anew && end.store.NextRetryAt != nil:
		// It is dead, and the person has only asked: whether another one is started is a decision of its own.
		end.store.NextRetryAt, end.alert, end.tried = nil, alertFailed, r.attempt
	case end.refused && end.store.NextRetryAt == nil:
		end.store.Message = domain.NotConfirmedBecause(end.store.Message)
	}
	return p.fail(ctx, r, end)
}

// attempt calls the platform once: about the open publication, or to start one. A post that came out is stored and
// announced, and err says whether that worked. Otherwise the ending is how the run ends.
func (p *Processor) attempt(ctx, running context.Context, r *run, stopRenewing func()) (end *ending, err error) {
	publisher, token, end := p.prepare(running, r)
	if end == nil && r.anew {
		end = p.giveUp(running, r)
	}
	if end != nil {
		p.leave(ctx, r)
		return end, nil
	}
	r.started = len(r.handle) == 0
	outcome, err := p.call(running, r, publisher, token)
	if outcome == nil || len(outcome.Steps) == 0 {
		p.leave(ctx, r)
	}
	if isPublished(outcome) {
		stopRenewing()
		rec, err := p.storePublished(ctx, r, outcome.ExternalPostID) // first of all: a process that ends now would lose it
		p.recordUsage(ctx, r, outcome)
		p.recordSteps(ctx, r, outcome)
		p.takesAgain(ctx, r)
		if rec.Changed {
			p.announce(ctx, r, publisher, token, outcome, commentsHeld(rec, err))
		}
		return nil, err
	}
	p.recordUsage(ctx, r, outcome)
	p.recordSteps(ctx, r, outcome)
	return p.judge(running, r, outcome, err), nil
}

// stuck reports whether the run works on a publication that a person may give up, and that has not gone on since.
func (r *run) stuck() bool { return r.post.MayGiveUp() && !r.moved }

// answered reports whether the platform has been asked about the open publication and does not confirm it. A dead one that
// ended because of a limit does not count: another one would meet the limit too, so the post waits.
func (e *ending) answered() bool {
	_, limited := limitOf(e.err)
	return e.pending || e.refused || e.store.DropHandle && !limited
}

// giveUp forgets the open publication. It is the last step before another one starts: whatever stops the run earlier
// leaves the post as it was.
func (p *Processor) giveUp(ctx context.Context, r *run) *ending {
	err := ctx.Err()
	if err == nil {
		storing, cancel := p.outliving(ctx)
		defer cancel()
		err = persist(storing, func(ctx context.Context) error { return p.store.DropPublishHandle(ctx, r.post.ID, r.id) })
	}
	if err != nil {
		return &ending{store: domain.RunFailure{Message: err.Error()}, err: err, alert: alertUnknown, reason: errInterrupted}
	}
	r.post.EncryptedPublishHandle, r.post.OutcomeUnknown = "", true
	return nil
}

// learntNothing ends a question about a publication that only a person can go on with, and that has not come out: the post
// stays as it was.
func learntNothing(r *run, end *ending) {
	end.store = domain.RunFailure{RetryCount: r.post.RetryCount, Message: r.post.LastErrorMessage}
	switch {
	case end.handedOver: // it had its 24 hours, and now it is known for whom
		end.store.Message, end.err, end.reason = domain.NotPostedMessage, errNotPosted, errNotPosted
	case end.pending:
		end.err, end.reason = errNotConfirmed, errNotConfirmed
	}
	if end.alert != alertFailed {
		end.alert = alertUnknown
	}
}

func isPublished(outcome *domain.PublishResult) bool {
	return outcome != nil && (outcome.ExternalPostID != "" || outcome.PublishedWithoutID)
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
	usage, _ := p.redis.GetChannelRateLimit(ctx, r.channel.RateLimitKey())
	if usage.MaxPercent() >= p.cfg.RateLimitThresholdPercent {
		end := blocked(32, fmt.Sprintf("Throttled: Channel rate-limit usage is %d%% (threshold %d%%), delayed 5m", usage.MaxPercent(), p.cfg.RateLimitThresholdPercent), errThrottled)
		if canWait(r.post) {
			next := time.Now().UTC().Add(throttleDelay)
			end.store.NextRetryAt, end.alert = &next, alertNone
		} else {
			end.tried = max(1, r.post.RetryCount) // the due scan would never take the post again
		}
		return nil, "", end
	}
	publisher, err := p.registry.Get(r.channel.Platform)
	if err != nil {
		end := blocked(0, err.Error(), credentials.ErrPlatformNotConfigured) // the API has the settings of the platform, this process has not
		end.err = err
		return nil, "", end
	}
	if !r.anew {
		// Before the token, so that a wrong key does not cost the channel its connection.
		if err := p.openHandle(ctx, r); err != nil {
			return nil, "", p.stillOpen(ctx, r, nil, &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: err.Error()}, err: err})
		}
	}
	starts, desc := len(r.handle) == 0, publisher.Describe() // otherwise the platform has taken the post already, and may not need its files any more
	if starts {
		if desc.HasLimits {
			if end := p.held(ctx, r); end != nil {
				return nil, "", end
			}
		}
		if desc.OwnMediaOnly {
			if err := p.checkMedia(ctx, r.post); err != nil {
				return nil, "", p.withoutMedia(r, err)
			}
		}
	}
	token, err := p.creds.AccessToken(ctx, &r.channel)
	if err != nil {
		return nil, "", p.withoutCredential(r, err)
	}
	if starts {
		// Before the question below: posts beyond the share would use up what all workspaces may ask.
		if end := p.overShare(ctx, r, publisher); end != nil {
			return nil, "", end
		}
	}
	if starts && desc.AccountMoves {
		// Any other doubt than another account is left to the publication itself.
		if _, err := p.creds.Verify(ctx, &r.channel, publisher, token); errors.Is(err, credentials.ErrChannelDisconnected) || errors.Is(err, credentials.ErrOtherAccount) {
			return nil, "", p.withoutCredential(r, err)
		}
		if token, err = p.creds.AccessToken(ctx, &r.channel); err != nil { // it may be a new one
			return nil, "", p.withoutCredential(r, err)
		}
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

// planRetry turns a final ending into a planned retry if an attempt is left. A post whose outcome is unknown is never
// sent again without a person's decision.
func (p *Processor) planRetry(r *run, end *ending) {
	if r.attempt >= r.post.MaxRetries || r.post.OutcomeUnknown {
		return
	}
	next := time.Now().UTC().Add(domain.RetryDelay(r.attempt))
	end.store.NextRetryAt, end.alert = &next, alertNone
}

// recordUsage stores what the platform said about its limits.
func (p *Processor) recordUsage(ctx context.Context, r *run, outcome *domain.PublishResult) {
	if outcome == nil || outcome.FinalRateLimit.MaxPercent() <= 0 {
		return
	}
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	_ = p.redis.SaveChannelRateLimit(ctx, r.channel.RateLimitKey(), outcome.FinalRateLimit)
	_ = p.store.UpdateChannelRateLimit(ctx, r.channel.ID, outcome.FinalRateLimit)
}

// recordSteps stores the calls of an attempt.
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
// attempt was cut and did not fail by itself. The order of the cases matters.
func (p *Processor) judge(running context.Context, r *run, outcome *domain.PublishResult, err error) *ending {
	pending, dead := outcome != nil && outcome.Pending, outcome != nil && outcome.Dead
	if err == nil {
		switch {
		case pending:
			err = errNoHandle
		case dead:
			err = errDead
		default:
			err = errEmptyResult
		}
	}
	end := &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: storedReason(err)},
		err: err, alert: alertFailed, stage: failedStage(outcome), tried: r.attempt, reason: err}
	var platErr domain.PublisherError
	switch {
	case errors.Is(err, domain.ErrOutcomeUnknown), len(r.handle) == 0 && (pending || r.unsaved):
		return unknown(running, r, err)
	case pending:
		return &ending{open: true, pending: true, handedOver: outcome.HandedOver}
	case dead: // nothing came out and nothing will: another attempt starts a new publication
		end.store.DropHandle = true
		if limit, ok := limitOf(err); ok {
			return p.limited(running, r, limit, end)
		}
		if errors.As(err, &platErr) {
			end.store.Code = platErr.ErrorCode()
			if platErr.IsRetryable() {
				p.planRetry(r, end)
			}
		}
		return end
	case len(r.handle) > 0:
		errors.As(err, &platErr)
		return p.stillOpen(running, r, platErr, end)
	case errors.As(err, &platErr):
		return p.refused(running, r, outcome, platErr, end)
	case outcome == nil || len(outcome.Steps) == 0 || domain.IsNothingPublic(err):
		if running.Err() != nil {
			end.reason = errInterrupted
		}
		if running.Err() != nil || errors.Is(err, errMediaUnread) {
			p.planRetry(r, end)
		}
		return end
	default:
		return unknown(running, r, err)
	}
}

// unknown ends an attempt after which the post may be public: it is not sent again without a person's decision.
func unknown(running context.Context, r *run, err error) *ending {
	end := &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: "outcome unknown: " + storedReason(err), OutcomeUnknown: true, DropHandle: true}, err: err, alert: alertUnknown}
	switch {
	case running.Err() != nil:
		end.reason = errInterrupted
	case plainReason(err) != "":
		end.reason = err // more is known than that the answer was not clear
	}
	return end
}

// stillOpen ends an attempt while a publication is open at the platform. The next attempt continues it, so it cannot
// post twice. platErr is the platform's refusal, if there was one.
func (p *Processor) stillOpen(running context.Context, r *run, platErr domain.PublisherError, end *ending) *ending {
	end.open = true
	if limit, ok := limitOf(end.err); ok {
		// Only this post waits: whether the platform takes other publications is another question. The longer it is
		// late, the longer it waits, up to Limits.WaitStep.
		end.alert = alertUnknown
		now := time.Now().UTC()
		wait := max(p.limitWait(limit), min(now.Sub(r.post.Due()), p.limits.WaitStep))
		return p.waitUntil(r, end, now.Add(wait), p.limitText(r, end.err))
	}
	if platErr != nil {
		end.store.Code = platErr.ErrorCode()
		if platErr.IsTokenInvalid() {
			renewable := r.channel.HasRefreshToken()
			if lost := p.tokenRefused(running, r); lost != nil {
				if renewable {
					end.store.Code, end.store.Message, end.err = 190, lost.Error(), lost
				}
				end.alert, end.stage, end.reason, end.lost = alertFailed, stageConnection, lost, lost
				return end
			}
		}
		end.refused = !platErr.IsTokenInvalid() && !platErr.IsRetryable()
	}
	end.alert, end.reason = alertUnknown, nil
	switch {
	case running.Err() != nil:
		end.reason = errInterrupted
	case platErr != nil && platErr.IsTokenInvalid():
		end.reason = errAccessRefused
	case plainReason(end.err) != "":
		end.reason = end.err
	}
	p.planRetry(r, end)
	return end
}

// tokenRefused reacts to a platform that refuses the access token. An error means that the channel is disconnected.
func (p *Processor) tokenRefused(running context.Context, r *run) error {
	if r.channel.HasRefreshToken() {
		// This alone does not disconnect the channel: its refresh token may still work. A new token now serves the next attempt.
		if _, err := p.creds.Renew(running, &r.channel); errors.Is(err, credentials.ErrChannelDisconnected) {
			return err
		}
		return nil
	}
	ctx, cancel := p.outliving(running)
	defer cancel()
	_ = p.store.UpdateChannelTokenStatus(ctx, r.channel.ID, domain.TokenStatusExpired, time.Now().UTC())
	return errChannelDisconnected
}

// refused ends an attempt the platform has answered with an error.
func (p *Processor) refused(running context.Context, r *run, outcome *domain.PublishResult, platErr domain.PublisherError, end *ending) *ending {
	if limit, ok := limitOf(end.err); ok {
		return p.limited(running, r, limit, end)
	}
	end.store.Code = platErr.ErrorCode()
	retryable := platErr.IsRetryable()
	if platErr.IsTokenInvalid() {
		renewable := r.channel.HasRefreshToken()
		lost := p.tokenRefused(running, r)
		if renewable && lost != nil {
			end.store.Code, end.store.Message = 190, lost.Error()
			end.err, end.stage, end.reason = lost, stageConnection, lost
			return end
		}
		if renewable {
			retryable = !anyStepSucceeded(outcome)
			end.reason = errAccessRefused
		}
	}
	if retryable {
		p.planRetry(r, end)
	}
	return end
}

// fail stores an ending and tells the operators. When it cannot be stored the post stays PROCESSING, and recovery ends
// it with its own alert; when it may have been stored they are told here, because then nobody else would.
func (p *Processor) fail(ctx context.Context, r *run, end *ending) error {
	end.store.NewRun = r.next
	storing, cancel := p.outliving(ctx)
	defer cancel()
	maybeStored := false
	err := persist(storing, func(ctx context.Context) error {
		err := p.store.MarkPostFailedOrRetry(ctx, r.post.ID, r.id, end.store)
		maybeStored = maybeStored || errors.Is(err, domain.ErrMaybeStored)
		return err
	})
	if errors.Is(err, domain.ErrRunConflict) || errors.Is(err, domain.ErrPostNotFound) {
		p.logger.Warn("The post has moved on or was deleted; the failure of this run is ignored", "post_id", r.post.ID, "error", end.err)
		return err
	}
	if err != nil {
		p.logger.Error("Could not store how the run ended; recovery will end it", "post_id", r.post.ID, "outcome", end.store.Message, "error", err)
		if !maybeStored {
			return end.err
		}
	} else if end.store.NextRetryAt != nil {
		p.logger.Warn("The post is tried again later", "post_id", r.post.ID, "attempt", r.attempt, "max_retries", r.post.MaxRetries, "next_retry_at", end.store.NextRetryAt, "error", end.err)
	}
	if end.alert == alertFailed && r.post.HasPublishHandle() && !end.store.DropHandle && !isDisconnected(end.reason) {
		end.alert = alertUnknown // the publication an earlier attempt has opened may still come out
	}
	telling, cancel := p.outliving(ctx)
	defer cancel()
	switch end.alert {
	case alertFailed:
		p.notifyFailed(telling, r.post, r.channel, end.stage, end.tried, end.reason)
	case alertUnknown:
		p.notifyUnknown(telling, r.post, r.channel, end.reason)
	case alertWaiting:
		p.notifyWaiting(telling, r.post, r.channel, end.reason, *end.store.NextRetryAt)
	}
	return end.err
}

// await ends a run whose platform is still working on the post. When it cannot be stored the post stays PROCESSING, and
// recovery plans an attempt that continues.
func (p *Processor) await(ctx context.Context, r *run) error {
	storing, cancel := p.outliving(ctx)
	defer cancel()
	err := persist(storing, func(ctx context.Context) error {
		return p.store.MarkPostAwaiting(ctx, r.post.ID, r.id, pollDelay(0))
	})
	if errors.Is(err, domain.ErrPostNotFound) {
		p.logger.Warn("The post was deleted while the platform is working on it", "post_id", r.post.ID)
		return err
	}
	if err != nil {
		p.logger.Error("Could not store that the platform is working on the post", "post_id", r.post.ID, "error", err)
		if !errors.Is(err, domain.ErrRunConflict) {
			return errNotRecorded
		}
	}
	return err
}

// storePublished stores a post that is on the platform. Only the caller that made the change announces it, or may have
// made it: with an error the record is that of a try that may have been stored.
func (p *Processor) storePublished(ctx context.Context, r *run, externalPostID string) (domain.PublishRecord, error) {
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
		return lost, errNotRecorded
	}
	if externalPostID != "" && rec.ExternalPostID != externalPostID {
		p.logger.Error("The post is on the platform twice", "post_id", r.post.ID, "stored_external_post_id", rec.ExternalPostID, "external_post_id", externalPostID)
	}
	return rec, nil
}

// commentsHeld says why the comments of a published post are not sent; nil: they are.
func commentsHeld(rec domain.PublishRecord, notStored error) error {
	if notStored == nil && !rec.Held {
		return errCommentsHeld // someone cancelled, edited or resent the post meanwhile: a person decides
	}
	return notStored
}

// announce posts the comments of a post that has just been published, unless they are held, and tells the operators. Every
// post that comes out passes here, whether a run or a question has found it out.
func (p *Processor) announce(ctx context.Context, r *run, publisher domain.PublisherPort, token string, outcome *domain.PublishResult, held error) {
	p.remarkExchange(ctx, r, publisher, outcome)
	p.logger.Info("Successfully published post to channel",
		"platform", r.channel.Platform, "post_id", r.post.ID, "channel_id", r.channel.ExternalID, "external_post_id", outcome.ExternalPostID)
	var posted int
	var failures []commentFailure
	switch {
	case held != nil:
		failures = p.refuseComments(ctx, r.post, held)
	case outcome.ExternalPostID == "":
		failures = p.refuseComments(ctx, r.post, errCommentsNoID)
	default:
		posted, failures = p.postComments(ctx, r.post, r.channel, publisher, token, outcome.ExternalPostID, r.attempt)
	}
	telling, cancel := p.outliving(ctx)
	defer cancel()
	p.notifyPublished(telling, r.post, r.channel, publisher, outcome, posted, failures)
	// After the comments, so their images are posted (or FAILED, which keeps them) before anything is deleted.
	p.scheduleMediaCleanup(ctx, r.post, outcome.ExternalPostID)
}
