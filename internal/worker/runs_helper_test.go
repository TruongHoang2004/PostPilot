package worker

import (
	"context"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// ProcessPostByID publishes a post in whatever status it is: a post that waits for its time is queued first, any other
// one gets the job a queue could still hold for it.
func (p *Processor) ProcessPostByID(ctx context.Context, id string) error {
	post, err := p.store.GetPostByID(ctx, id)
	if err != nil {
		return err
	}
	if post.Status == domain.PostStatusScheduled || post.Status == domain.PostStatusFailed {
		if post, err = p.store.QueuePost(ctx, id, post.PublishRun, post.ScheduledAt); err != nil {
			return err
		}
	}
	return p.ProcessJob(ctx, post.Job(time.Now()))
}

func publishedAs(ctx context.Context, s database.Store, id, externalID string) error {
	return publishedAsAt(ctx, s, id, externalID, time.Now().UTC())
}

func publishedAsAt(ctx context.Context, s database.Store, id, externalID string, at time.Time) error {
	_, err := s.MarkPostPublished(ctx, id, domain.Publication{ExternalPostID: externalID, PublishedAt: at})
	return err
}

// failedPost ends a waiting post as an earlier attempt would have.
func failedPost(ctx context.Context, s database.Store, id string, retries, code int, message string) error {
	post, err := s.GetPostByID(ctx, id)
	if err != nil {
		return err
	}
	if post, err = s.QueuePost(ctx, id, post.PublishRun, post.ScheduledAt); err != nil {
		return err
	}
	return s.MarkPostFailedOrRetry(ctx, id, post.PublishRun, domain.RunFailure{RetryCount: retries, Code: code, Message: message})
}
