package worker

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

var (
	// ErrStillRunning: the caller stopped waiting; the run goes on and stores its outcome.
	ErrStillRunning = errors.New("the post is still being published")
	// ErrNotStarted: this process takes no further run now, or could not start this one. Push the job of the post: it is
	// still QUEUED, or, if only the answer to the start was lost, the job is ignored and recovery ends the post.
	ErrNotStarted = errors.New("the post could not be published at once")
	errPanicked   = errors.New("publishing the post failed unexpectedly")
)

// PublishDirect publishes a QUEUED post in this process and waits for the result, but only until ctx ends or
// Limits.DirectWait has passed. Posts of platforms with OwnMediaOnly are left to the worker process, which reads their files.
// So are those of a platform that is not set up here: the worker may have its settings, and says so if it has not.
func (p *Processor) PublishDirect(ctx context.Context, post *domain.Post) error {
	if desc, ok := p.registry.Describe(post.Platform); !ok || desc.OwnMediaOnly {
		return ErrNotStarted
	}
	select {
	case p.direct <- struct{}{}:
	default:
		return ErrNotStarted
	}
	if !p.begin() {
		<-p.direct
		return ErrNotStarted
	}
	ended := make(chan error, 1)
	go func() {
		defer p.active.Done()
		defer func() { <-p.direct }()
		defer func() {
			// Without this the panic would end the API for everybody. Recovery ends the post. The value of the panic is
			// not logged: it may hold what the platform answered.
			if panicked := recover(); panicked != nil {
				p.logger.Error("Publishing a post panicked", "post_id", post.ID, "type", fmt.Sprintf("%T", panicked), "stack", string(debug.Stack()))
				ended <- errPanicked
			}
		}()
		running, release := p.detach(ctx)
		defer release()
		ended <- p.publish(running, post, false)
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
