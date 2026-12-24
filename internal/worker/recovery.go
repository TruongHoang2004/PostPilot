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
		tell, err := p.recoverAll(ctx)
		if p.begin() {
			go func() { // a chat that does not answer must not hold up the next recovery
				defer p.active.Done()
				tell()
			}()
		} else {
			tell()
		}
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
func (p *Processor) RecoverAll(ctx context.Context) error {
	tell, err := p.recoverAll(ctx)
	tell()
	return err
}

// recoverAll recovers the abandoned posts of every workspace. tell sends the alerts about them.
func (p *Processor) recoverAll(ctx context.Context) (tell func(), err error) {
	var alerts []func()
	tell = func() {
		for _, alert := range alerts {
			alert()
		}
	}
	orgs, err := p.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		return tell, err
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			break
		}
		ended, err := p.recoverWorkspace(domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID}))
		alerts = append(alerts, ended...)
		if err != nil {
			return tell, err
		}
	}
	return tell, nil
}

// recoverWorkspace recovers the abandoned posts of the workspace in ctx and returns the alerts about them. What has been stored
// is also pushed and told when ctx ends or the commit's answer is lost.
func (p *Processor) recoverWorkspace(ctx context.Context) (alerts []func(), err error) {
	ctx = context.WithoutCancel(ctx)
	recovered, err := p.store.RecoverRuns(ctx, p.limits.Ages)
	for _, r := range recovered {
		post := r.Post
		if r.Action == domain.RecoveredQueued {
			p.logger.Warn("The job of a queued post is pushed again", "post_id", post.ID)
			if err := p.redis.EnqueuePublishJob(ctx, post.Job(time.Now().UTC())); err != nil {
				p.logger.Error("Could not push the job; recovery tries again", "post_id", post.ID, "error", err)
			}
			continue
		}
		if post.NextRetryAt != nil {
			p.logger.Warn("The interrupted publication of a post is continued later", "post_id", post.ID)
			continue
		}
		p.logger.Error("An abandoned post was ended", "post_id", post.ID, "may_be_public", post.MayBePublic())
		alerts = append(alerts, func() { p.tellEnded(ctx, &post, r.Action) })
	}
	return alerts, err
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
