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
		if err := p.RecoverAll(ctx); err != nil {
			// The runs of every process could not renew either: let them do that before they count as abandoned.
			p.logger.Error("Recovery failed", "error", err)
			next.Reset(p.limits.RecoverFirst)
			continue
		}
		next.Reset(p.limits.RecoverEvery)
	}
}

// RecoverAll recovers the abandoned posts of every workspace. It stops at the first error.
func (p *Processor) RecoverAll(ctx context.Context) error {
	orgs, err := p.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if ctx.Err() != nil {
			return nil
		}
		if err := p.Recover(domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org.ID})); err != nil {
			return err
		}
	}
	return nil
}

// Recover recovers the abandoned posts of the workspace in ctx. What has been stored is also pushed and told when ctx
// ends or the commit's answer is lost.
func (p *Processor) Recover(ctx context.Context) error {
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
		channel := domain.Channel{ID: post.ChannelID, Name: post.ChannelID}
		if c, err := p.store.GetChannelByID(ctx, post.ChannelID); err == nil {
			channel = *c
		}
		telling, cancel := p.outliving(ctx)
		if post.MayBePublic() {
			p.notifyUnknown(telling, &post, channel, errInterrupted)
		} else {
			p.notifyFailed(telling, &post, channel, stageQueue, 1, errQueuedTooLong)
		}
		cancel()
	}
	return err
}
