package worker

import (
	"context"
	"errors"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

var (
	// ErrStillRunning: the caller stopped waiting; the run goes on and stores its outcome.
	ErrStillRunning = errors.New("the post is still being published")
	// ErrNoSlot: this process takes no further run now. The post is still QUEUED: push its job.
	ErrNoSlot = errors.New("no free slot to publish the post at once")
)

// PublishDirect publishes a QUEUED post in this process and waits for the result, but only until ctx ends or
// Limits.DirectWait has passed.
func (p *Processor) PublishDirect(ctx context.Context, post *domain.Post) error {
	select {
	case p.direct <- struct{}{}:
	default:
		return ErrNoSlot
	}
	if !p.begin() {
		<-p.direct
		return ErrNoSlot
	}
	ended := make(chan error, 1)
	go func() {
		defer p.active.Done()
		defer func() { <-p.direct }()
		running, release := p.detach(ctx)
		defer release()
		ended <- p.publish(running, post)
	}()
	wait := time.NewTimer(p.limits.DirectWait)
	defer wait.Stop()
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
	case <-wait.C:
	}
	return ErrStillRunning
}
