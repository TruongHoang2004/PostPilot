package worker

import (
	"context"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Recovery finds posts whose process or job is gone. Without it they would stay QUEUED or PROCESSING for ever, without
// an alert.

func (p *Processor) recoveryLoop(ctx context.Context) {
	next := time.NewTimer(p.limits.RecoverFirst)
	defer next.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-next.C:
		}
		err := p.recoverAll(ctx, p.tellLater)
		if err != nil {
			// The runs of every process could not renew either: let them do that before they count as abandoned.
			p.logger.Error("Recovery failed", "error", err)
			next.Reset(p.limits.RecoverFirst)
			continue
		}
		next.Reset(p.limits.RecoverEvery)
	}
}

// RecoverAll recovers the abandoned posts of every workspace and tells the operators. It stops at the first error.
func (p *Processor) RecoverAll(ctx context.Context) error { return p.recoverAll(ctx, inTurn) }

// recoverAll hands the alerts of a workspace to tell at once, because no later recovery finds those posts again. Lost jobs
// are pushed at the end: a queue that does not answer holds up no alert and no workspace, and a later recovery finds them
// again.
func (p *Processor) recoverAll(ctx context.Context, tell func(alerts []func())) error {
	orgs, err := p.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		return err
	}
	var jobs []func()
	defer func() { inTurn(jobs) }()
	for _, org := range orgs {
		if ctx.Err() != nil {
			return nil
		}
		alerts, lost, err := p.recoverWorkspace(domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID}))
		tell(alerts)
		jobs = append(jobs, lost...)
		if err != nil {
			return err
		}
	}
	return nil
}

func inTurn(steps []func()) {
	for _, step := range steps {
		step()
	}
}

// tellLater sends alerts, one after another, while recovery goes on: a chat that does not answer must not hold it up.
func (p *Processor) tellLater(alerts []func()) {
	if len(alerts) == 0 {
		return
	}
	if !p.begin() {
		inTurn(alerts)
		return
	}
	go func() {
		defer p.active.Done()
		p.telling.Lock()
		defer p.telling.Unlock()
		inTurn(alerts)
	}()
}

// recoverWorkspace recovers the abandoned posts of the workspace in ctx. It returns the alerts about them and the pushes of
// lost jobs, also when ctx ends or the answer to the commit is lost.
func (p *Processor) recoverWorkspace(ctx context.Context) (alerts, jobs []func(), err error) {
	ctx = context.WithoutCancel(ctx)
	recovered, err := p.store.RecoverRuns(ctx, p.limits.Ages)
	for _, r := range recovered {
		post := r.Post
		switch {
		case r.Action == domain.RecoveredQueued:
			jobs = append(jobs, func() {
				p.logger.Warn("The job of a queued post is pushed again", "post_id", post.ID)
				if err := p.redis.EnqueuePublishJob(ctx, post.Job(time.Now().UTC())); err != nil {
					p.logger.Error("Could not push the job; recovery tries again", "post_id", post.ID, "error", err)
				}
			})
		case post.NextRetryAt != nil:
			p.logger.Warn("The interrupted publication of a post is continued later", "post_id", post.ID)
		default:
			p.logger.Error("An abandoned post was ended", "post_id", post.ID, "may_be_public", post.MayBePublic())
			alerts = append(alerts, func() { p.tellEnded(ctx, &post, r.Action) })
		}
	}
	return alerts, jobs, err
}

func (p *Processor) tellEnded(ctx context.Context, post *domain.Post, action domain.RecoveryAction) {
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	channel := domain.Channel{ID: post.ChannelID, Name: post.ChannelID}
	if c, err := p.store.GetChannelByID(ctx, post.ChannelID); err == nil {
		channel = *c
	}
	reason := errInterrupted
	if action == domain.RecoveredLate {
		reason = errQueuedTooLong
	}
	if post.MayBePublic() {
		p.notifyUnknown(ctx, post, channel, reason)
	} else {
		p.notifyFailed(ctx, post, channel, stageQueue, 1, reason)
	}
}
