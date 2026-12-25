package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// When a platform takes no further publication, its posts wait without using up attempts, and nobody asks it again before
// it makes sense. What has to wait stands in Redis and only saves calls that cannot succeed: without it the posts are
// tried, and the platform answers for itself.

func channelHold(c domain.Channel) string { return "channel:" + c.ID }
func platformHold(c domain.Channel) string {
	return "platform:" + string(domain.NormalizePlatform(c.Platform))
}

// limitReason is why a post has to wait, or could not, as operators read it.
type limitReason string

func (r limitReason) Error() string { return string(r) }

func limitOf(err error) (domain.Limit, bool) {
	var limited domain.LimitedError
	if !errors.As(err, &limited) {
		return domain.Limit{}, false
	}
	return limited.PublisherLimit()
}

// limitText is the reason of a limit in the adapter's words, or in general ones.
func (p *Processor) limitText(r *run, err error) string {
	if own := operatorText(err); own != "" {
		return own
	}
	return throttledReason(p.wording(r.channel))
}

func (p *Processor) limitWait(limit domain.Limit) time.Duration {
	return min(max(limit.Wait, p.limits.HoldMin), p.limits.HoldMax)
}

// limited ends a start that the platform has refused because of a limit, and lets the others that share the limit wait.
// If it refuses again after such a wait, they wait twice as long, up to Limits.WaitStep: a platform that does not tell how
// long its limit lasts would be asked every minute, and every time counts against the share of the workspace.
func (p *Processor) limited(ctx context.Context, r *run, limit domain.Limit, end *ending) *ending {
	name := channelHold(r.channel)
	if limit.Scope == domain.LimitPlatform {
		name = platformHold(r.channel)
	}
	storing, cancel := p.outliving(ctx)
	defer cancel()
	last, err := p.redis.LastHold(storing, name)
	if err != nil {
		p.logger.Warn("Cannot see how long the platform was held before", "hold", name, "error", err)
	}
	wait := p.limitWait(limit)
	if !last.Stands() {
		wait = max(wait, min(2*last.Wait, p.limits.WaitStep))
	}
	hold := redis.Hold{Until: time.Now().UTC().Add(wait), Reason: p.limitText(r, end.err), Wait: max(wait, last.Wait)}
	if last.Until.After(hold.Until) {
		hold = last // of another start, refused at the same time
	} else if err := p.redis.Hold(storing, name, hold); err != nil {
		p.logger.Warn("A limit could not be shared; other posts will find out themselves", "hold", name, "error", err)
	}
	p.logger.Warn("The platform takes no further publication for now", "hold", name, "until", hold.Until)
	return p.waitUntil(r, end, hold.Until, hold.Reason)
}

// takesAgain is called when the platform has everything of a post or has published it. If this run has started it, the
// platform takes posts, and its next refusal is a new one.
func (p *Processor) takesAgain(ctx context.Context, r *run) {
	if desc, _ := p.registry.Describe(r.channel.Platform); !desc.HasLimits || !r.started {
		return
	}
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	if err := p.redis.Forget(ctx, channelHold(r.channel), platformHold(r.channel)); err != nil {
		p.logger.Warn("Cannot forget how long the platform was held", "post_id", r.post.ID, "error", err)
	}
}

// held ends an attempt before it sends anything if the channel or the platform has to wait; nil: neither has to. When a
// wait is over, one post of each workspace asks for the others: the refused starts of a dozen worker loops could use up the
// share of the day. If it does not get so far, it has to leave. Workspaces do not wait for each other: what the platform
// refuses may be the post, and a batch of such posts would hold up everybody.
func (p *Processor) held(ctx context.Context, r *run) *ending {
	names := []string{channelHold(r.channel), platformHold(r.channel)}
	hold, err := p.redis.Enter(ctx, p.limits.HoldMin, r.post.OrganizationID, names...)
	r.entered = err == nil && hold.Until.IsZero()
	if err == nil && !r.entered && (r.anew || !canWait(r.post)) {
		// A person has sent it on its way, and it would get no other try: it goes on beside the one that asks.
		hold, err = p.redis.Held(ctx, names...)
	}
	if err != nil {
		p.logger.Warn("Cannot see whether the platform is held", "post_id", r.post.ID, "error", err)
		return nil
	}
	if hold.Until.IsZero() {
		return nil
	}
	return p.waitUntil(r, p.unsent(r, hold.Reason, "Throttled: %s takes no further post until %s", hold.Until), hold.Until, hold.Reason)
}

// leave lets the next post of the workspace ask the platform, if this run may but has sent nothing.
func (p *Processor) leave(ctx context.Context, r *run) {
	if !r.entered {
		return
	}
	r.entered = false
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	if err := p.redis.Leave(ctx, r.post.OrganizationID, channelHold(r.channel), platformHold(r.channel)); err != nil {
		p.logger.Warn("Other posts wait for one that does not ask the platform", "post_id", r.post.ID, "error", err)
	}
}

// share is the part of a quota of all workspaces that one of them may use.
type share struct {
	name         string // of its counter
	publications int
	ends         time.Time
}

func shareOf(quota domain.SharedQuota, platform domain.PlatformType, organizationID string) share {
	publications, period, ends := quota.WorkspaceShare(time.Now())
	return share{strings.Join([]string{string(domain.NormalizePlatform(platform)), period, strings.ToLower(organizationID)}, ":"), publications, ends.UTC()}
}

// counted is how long the counter is kept: until the clocks of all processes agree that the period is over.
func (s share) counted(now time.Time) time.Duration { return s.ends.Add(24 * time.Hour).Sub(now) }

func shareReason(desc domain.PlatformDescriptor) string {
	return "workspace đã dùng hết lượt đăng " + desc.DisplayName + " hôm nay"
}

// overShare counts a start against the workspace's share, and ends the attempt if that is used up; nil: it is not, or
// there is no such quota. A start the platform refuses counts too: it does for the platform.
func (p *Processor) overShare(ctx context.Context, r *run, publisher domain.PublisherPort) *ending {
	quota, ok := publisher.(domain.SharedQuota)
	if !ok {
		return nil
	}
	share := shareOf(quota, r.channel.Platform, r.post.OrganizationID)
	left, err := p.redis.TakeShare(ctx, share.name, share.publications, share.counted(time.Now()))
	if err != nil {
		p.logger.Warn("Cannot count the publications of the workspace", "post_id", r.post.ID, "error", err)
	}
	if left || err != nil {
		return nil
	}
	reason := shareReason(publisher.Describe())
	return p.waitUntil(r, p.unsent(r, reason, "Throttled: the workspace has used up its share of %s until %s", share.ends), share.ends, reason)
}

func (p *Processor) unsent(r *run, reason, format string, until time.Time) *ending {
	err := fmt.Errorf(format, p.wording(r.channel).DisplayName, until.Format(time.RFC3339))
	return &ending{store: domain.RunFailure{Message: explained(reason, err)}, err: err, alert: alertFailed, stage: stageConnection}
}

// waitUntil plans the next try of a post its platform does not take for now. It uses up no attempt. The post fails for
// good if the next try would be too long after it was due, or if the due scan would never take it again.
func (p *Processor) waitUntil(r *run, end *ending, until time.Time, reason string) *ending {
	end.store.RetryCount, end.store.Code, end.reason = r.post.RetryCount, domain.ErrorCodeLimited, limitReason(reason)
	due := r.post.Due()
	if !canWait(r.post) || until.After(due.Add(p.limits.Ages.TooLate)) {
		end.tried = max(1, r.post.RetryCount)
		return end
	}
	end.store.NextRetryAt, end.alert = &until, alertNone
	if long := due.Add(p.limits.TellWait); until.After(long) && !toldToWait(r.post, long) {
		end.alert = alertWaiting
	}
	return end
}

// canWait reports whether the due scan would take the post again.
func canWait(post *domain.Post) bool {
	return post.RetryCount < post.MaxRetries && !post.OutcomeUnknown
}

// toldToWait reports whether the operators know that the post waits: it did before, for as long. When the time it waited
// for has not come yet, a person has pressed the button since, and hears what became of it.
func toldToWait(post *domain.Post, long time.Time) bool {
	last := post.NextRetryAt
	return post.LastErrorCode == domain.ErrorCodeLimited && last != nil && last.After(long) && !last.After(time.Now())
}

// Wait is why and how long no post of a platform can be published.
type Wait struct {
	Until  time.Time
	Reason string // as operators read it
}

// AskAgain is called when a person wants a post published now, anew: also if a publication is open. It releases the post's
// channel: the person may have removed the cause, and one call tells. The post does not wait for another one of the
// workspace that asks either. Asking again does not help against a limit of the whole platform or a share that is used up:
// that is what it returns. nil: the post can be started, or goes on with its publication.
func (p *Processor) AskAgain(ctx context.Context, post *domain.Post, anew bool) *Wait {
	publisher, err := p.registry.Get(post.Platform)
	if err != nil || !publisher.Describe().HasLimits || post.HasPublishHandle() && !anew {
		return nil
	}
	channel := domain.Channel{ID: post.ChannelID, Platform: post.Platform}
	hold, err := p.redis.Held(ctx, platformHold(channel))
	if err != nil {
		p.logger.Warn("Cannot see whether the platform is held", "post_id", post.ID, "error", err)
	}
	if !hold.Until.IsZero() {
		return &Wait{hold.Until, hold.Reason}
	}
	if quota, ok := publisher.(domain.SharedQuota); ok {
		share := shareOf(quota, post.Platform, post.OrganizationID)
		started, err := p.redis.Share(ctx, share.name)
		if err != nil {
			p.logger.Warn("Cannot see the share of the workspace", "post_id", post.ID, "error", err)
		}
		if started >= share.publications {
			return &Wait{share.ends, shareReason(publisher.Describe())}
		}
	}
	group := post.OrganizationID
	if err := errors.Join(p.redis.Release(ctx, group, channelHold(channel)), p.redis.Leave(ctx, group, platformHold(channel))); err != nil {
		p.logger.Warn("Cannot release the channel", "post_id", post.ID, "error", err)
	}
	return nil
}

// pollPause is the wait before the next question after one that ended with err.
func (p *Processor) pollPause(waited time.Duration, err error) time.Duration {
	pause := pollDelay(waited)
	if limit, ok := limitOf(err); ok {
		pause = max(pause, min(limit.Wait, p.limits.PollPause))
	}
	return pause
}

// operatorZone is the time zone of the operators. Vietnam has one, without summer time.
var operatorZone = time.FixedZone("Asia/Ho_Chi_Minh", 7*60*60)

// notifyWaiting reports a post that has to wait for its platform.
func (p *Processor) notifyWaiting(ctx context.Context, post *domain.Post, channel domain.Channel, reason error, until time.Time) {
	p.notifyPost(ctx, post, []string{"⏳ Tạm hoãn · " + channel.Name, "Lý do: " + failureReason(p.wording(channel), reason),
		"Thử lại lúc " + until.In(operatorZone).Format("15:04, 02/01")})
}
