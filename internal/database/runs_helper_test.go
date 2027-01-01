package database

import (
	"context"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func publishedAs(ctx context.Context, s Store, id, externalID string, at time.Time) error {
	_, err := s.MarkPostPublished(ctx, id, domain.Publication{ExternalPostID: externalID, PublishedAt: at})
	return err
}

// queuedPost queues a post that waits for its time, startedPost also starts it.
func queuedPost(ctx context.Context, s Store, id string) (*domain.Post, error) {
	post, err := s.GetPostByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.QueuePost(ctx, id, post.PublishRun, post.ScheduledAt)
}

func startedPost(ctx context.Context, s Store, id string) (*domain.Post, error) {
	post, err := queuedPost(ctx, s, id)
	if err != nil {
		return nil, err
	}
	return s.StartPost(ctx, id, post.PublishRun, domain.NewRunID())
}
