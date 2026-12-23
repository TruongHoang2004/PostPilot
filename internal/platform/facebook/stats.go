package facebook

import (
	"context"
	"errors"
	"net/url"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

var _ domain.PageStatsReader = (*PublisherAdapter)(nil)

// GetPageSnapshot reads a Page's follower and like counts (pages_read_engagement).
func (c *Client) GetPageSnapshot(ctx context.Context, pageID, token string) (*domain.PageSnapshot, error) {
	q := url.Values{}
	q.Set("fields", "followers_count,fan_count")
	q.Set("access_token", token)
	res, _, err := c.Get(ctx, pageID, q)
	if err != nil {
		return nil, err
	}
	return &domain.PageSnapshot{Followers: intField(res, "followers_count"), Fans: intField(res, "fan_count")}, nil
}

// GetPostEngagement reads reactions, comments and (for feed posts) shares of a published object.
// Videos published through /videos are stored by video id, which has no shares field.
func (c *Client) GetPostEngagement(ctx context.Context, objectID, token string, withShares bool) (*domain.PostEngagement, error) {
	fields := "reactions.limit(0).summary(total_count),comments.limit(0).summary(total_count)"
	if withShares {
		fields += ",shares"
	}
	q := url.Values{}
	q.Set("fields", fields)
	q.Set("access_token", token)
	res, _, err := c.Get(ctx, objectID, q)
	if err != nil {
		if isObjectMissing(err) {
			return &domain.PostEngagement{Missing: true}, nil
		}
		return nil, err
	}
	e := &domain.PostEngagement{
		Reactions: summaryTotal(res, "reactions"),
		Comments:  summaryTotal(res, "comments"),
	}
	if shares, ok := res["shares"].(map[string]any); ok {
		e.Shares = intField(shares, "count")
	}
	return e, nil
}

// isObjectMissing: Graph answers code 100 / subcode 33 ("Object with ID ... does not exist") for a
// deleted or removed post. The same answer covers missing permissions, which a valid Page token reading
// its own post does not hit; callers confirm over several checks before acting on it.
func isObjectMissing(err error) bool {
	var g *GraphAPIError
	return errors.As(err, &g) && g.Code == 100 && g.ErrorSubcode == 33
}

func intField(m map[string]any, key string) int {
	if v, ok := m[key].(float64); ok {
		return int(v)
	}
	return 0
}

func summaryTotal(m map[string]any, edge string) int {
	obj, ok := m[edge].(map[string]any)
	if !ok {
		return 0
	}
	sum, ok := obj["summary"].(map[string]any)
	if !ok {
		return 0
	}
	return intField(sum, "total_count")
}

// PageSnapshot implements domain.PageStatsReader.
func (a *PublisherAdapter) PageSnapshot(ctx context.Context, req domain.PageStatsRequest) (*domain.PageSnapshot, error) {
	return a.client.GetPageSnapshot(ctx, req.Channel.ExternalID, req.AccessToken)
}

// PostEngagement implements domain.PageStatsReader.
func (a *PublisherAdapter) PostEngagement(ctx context.Context, req domain.PostStatsRequest) (*domain.PostEngagement, error) {
	withShares := req.MediaType != domain.MediaTypeVideo
	e, err := a.client.GetPostEngagement(ctx, req.ExternalPostID, req.AccessToken, withShares)
	// Reels stored before page-prefixed ids carry a bare id that Graph resolves as a legacy status (code 12).
	var g *GraphAPIError
	if prefixed := pagePostID(req.Channel.ExternalID, req.ExternalPostID); err != nil && prefixed != req.ExternalPostID &&
		errors.As(err, &g) && g.Code == 12 {
		e, err = a.client.GetPostEngagement(ctx, prefixed, req.AccessToken, withShares)
	}
	return e, err
}
