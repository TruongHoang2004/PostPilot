package worker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Polling asks the platforms about posts in AWAITING_PLATFORM, through the same Publish call that would continue an
// interrupted publication. Limits.PollPlaces workspaces are polled at once and none waits for the comments of another.

// errNotConfirmed ends the wait for a platform that has not said what became of the post.
var errNotConfirmed = errors.New("not confirmed within 24 hours")

// pollDelay is the wait before the next question about a post that has waited this long.
func pollDelay(waited time.Duration) time.Duration {
	switch {
	case waited < 10*time.Minute:
		return 30 * time.Second
	case waited < time.Hour:
		return 2 * time.Minute
	}
	return 10 * time.Minute
}

// polls shares the places among the workspaces.
type polls struct {
	mu    sync.Mutex
	queue []string        // workspaces that wait for a place, the longest waiting first
	known map[string]bool // in the queue or being served
	taken int             // places in use
}

func (q *polls) add(org string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.known[org] {
		q.known[org] = true
		q.queue = append(q.queue, org)
	}
}

// take gives the next workspace a place.
func (q *polls) take(places int) (org string, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.taken >= places || len(q.queue) == 0 {
		return "", false
	}
	org, q.queue = q.queue[0], q.queue[1:]
	q.taken++
	return org, true
}

func (q *polls) leave() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.taken--
}

func (q *polls) served(org string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.known, org)
}

func (p *Processor) pollLoop(ctx context.Context) {
	tick := time.NewTicker(p.cfg.SchedulerInterval)
	defer tick.Stop()
	for {
		p.PollTick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// PollTick gives every workspace a turn. It does not wait for them: a workspace that is still being served, or still
// waits for its place, is left as it is.
func (p *Processor) PollTick(ctx context.Context) {
	orgs, err := p.store.ListOrganizationsForWorker(ctx)
	if err != nil {
		p.logger.Error("Cannot list workspaces for polling", "error", err)
		return
	}
	for _, org := range orgs {
		p.polls.add(org.ID)
	}
	p.servePolls(ctx)
}

// servePolls fills the free places.
func (p *Processor) servePolls(ctx context.Context) {
	for ctx.Err() == nil {
		org, ok := p.polls.take(p.limits.PollPlaces)
		if !ok {
			return
		}
		if !p.begin() {
			p.polls.leave()
			p.polls.served(org)
			return
		}
		go func() {
			defer p.active.Done()
			leave := sync.OnceFunc(func() {
				p.polls.leave()
				p.servePolls(ctx)
			})
			more := p.Poll(domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: org}), leave)
			p.polls.served(org)
			if more {
				p.polls.add(org) // behind everyone who waits
			}
			leave()
			p.servePolls(ctx)
		}()
	}
}

// Poll is one turn of the workspace in ctx: it asks about its due posts, one after the other. A turn ends after a post
// that was published, because its comments take time: aside is called before them. It reports whether more may be due.
func (p *Processor) Poll(ctx context.Context, aside func()) (more bool) {
	started := time.Now()
	for range p.limits.PollPosts {
		if ctx.Err() != nil || time.Since(started) >= p.limits.PollTurn {
			break
		}
		awaiting, err := p.store.ClaimPoll(ctx, p.limits.PollLease)
		if errors.Is(err, domain.ErrRunConflict) {
			continue // it ended right after it was claimed
		}
		if err != nil {
			if ctx.Err() == nil {
				p.logger.Error("Could not look for posts to ask about", "error", err)
			}
			return false
		}
		if awaiting == nil {
			return false
		}
		running, release := p.detach(ctx)
		announce := p.ask(running, awaiting)
		if announce != nil {
			aside()
			announce()
		}
		release()
		if announce != nil {
			break
		}
	}
	return ctx.Err() == nil
}

// ask asks about one post and stores what follows. A published post still has to be announced.
func (p *Processor) ask(ctx context.Context, awaiting *domain.AwaitingPost) (announce func()) {
	r := &run{id: awaiting.Post.PublishRun, next: domain.NewRunID(), post: awaiting.Post, attempt: awaiting.Post.RetryCount + 1}
	channel, err := p.store.GetChannelByID(ctx, r.post.ChannelID)
	if err != nil {
		p.logger.Error("Cannot load the channel of a waiting post", "post_id", r.post.ID, "error", err)
		return nil // asked again when the claim lapses
	}
	r.channel = *channel

	publisher, token, end := p.preparePoll(ctx, r)
	var outcome *domain.PublishResult
	if end == nil {
		calling, cancel := context.WithTimeout(ctx, p.limits.PollCall)
		outcome, err = p.call(calling, r, publisher, token)
		cancel()
		if isPublished(outcome) {
			rec, err := p.storePublished(ctx, r, outcome.ExternalPostID)
			p.recordUsage(ctx, r, outcome)
			p.recordSteps(ctx, r, outcome)
			if !rec.Changed {
				return nil
			}
			return func() { p.announce(ctx, r, publisher, token, outcome.ExternalPostID, commentsHeld(rec, err)) }
		}
		p.recordUsage(ctx, r, outcome)
		end = p.judge(ctx, r, outcome, err)
	}
	if end.lost != nil {
		// Asking goes on: the channel may be connected again within the 24 hours.
		p.logger.Warn("The channel of a waiting post is disconnected", "post_id", r.post.ID, "error", end.lost)
		p.notifyDisconnected(ctx, r.channel)
	}
	if end.open {
		if awaiting.Waited < p.limits.PollFor {
			if end.err != nil {
				p.logger.Warn("The platform was asked in vain", "post_id", r.post.ID, "error", end.err)
			}
			if err := p.store.PlanPoll(ctx, r.post.ID, r.id, pollDelay(awaiting.Waited)); err != nil {
				p.logger.Warn("Next question not planned; it follows when the claim lapses", "post_id", r.post.ID, "error", err)
			}
			return nil
		}
		end = &ending{store: domain.RunFailure{RetryCount: r.attempt, Message: "outcome unknown: " + errNotConfirmed.Error()},
			err: errNotConfirmed, alert: alertUnknown, reason: errNotConfirmed}
	}
	p.recordSteps(ctx, r, outcome)
	_ = p.fail(ctx, r, end) // logged there
	return nil
}

// preparePoll gets what a question needs. An open ending means that the platform cannot be asked now.
func (p *Processor) preparePoll(ctx context.Context, r *run) (domain.PublisherPort, string, *ending) {
	if !r.post.HasPublishHandle() {
		return nil, "", unknown(ctx, r, errNoHandle) // a call without a handle would start another publication
	}
	if !r.channel.IsUsable() {
		return nil, "", &ending{open: true}
	}
	publisher, err := p.registry.Get(r.channel.Platform)
	if err != nil {
		return nil, "", &ending{open: true, err: err}
	}
	// Before the token, so that a wrong key does not cost the channel its connection.
	if err := p.openHandle(ctx, r); err != nil {
		return nil, "", &ending{open: true, err: err}
	}
	token, err := p.creds.AccessToken(ctx, &r.channel)
	if err != nil {
		end := &ending{open: true, err: err}
		if errors.Is(err, credentials.ErrChannelDisconnected) {
			end.lost = err
		}
		return nil, "", end
	}
	return publisher, token, nil
}
