package facebook

import (
	"context"
	"errors"
	"net/url"
	"strings"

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
//
// Reels published before page-prefixed ids were stored carry a bare post id that Graph does not read as a
// post, so a bare id is also tried as "{page_id}_{post_id}" (first for reels). Videos from /videos keep
// their bare video id, which is tried first. The post counts as missing only when every form says so: a
// form that errors otherwise must not turn into a false "removed" alert.
func (a *PublisherAdapter) PostEngagement(ctx context.Context, req domain.PostStatsRequest) (*domain.PostEngagement, error) {
	ids := []string{req.ExternalPostID}
	if prefixed := pagePostID(req.Channel.ExternalID, req.ExternalPostID); prefixed != req.ExternalPostID {
		if req.MediaType == domain.MediaTypeReel {
			ids = []string{prefixed, req.ExternalPostID}
		} else {
			ids = append(ids, prefixed)
		}
	}
	withShares := req.MediaType != domain.MediaTypeVideo
	var lastErr error
	for _, id := range ids {
		e, err := a.client.GetPostEngagement(ctx, id, req.AccessToken, withShares)
		if err != nil && withShares && isUnknownField(err) {
			e, err = a.client.GetPostEngagement(ctx, id, req.AccessToken, false)
		}
		var g *GraphAPIError
		switch {
		case err == nil && !e.Missing:
			return e, nil
		case err == nil:
			continue // missing in this form; try the next
		case errors.As(err, &g) && (g.IsRateLimited() || g.IsTokenInvalid()):
			return nil, err
		default:
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &domain.PostEngagement{Missing: true}, nil
}

// isUnknownField: Graph rejects a field the object type does not have (e.g. shares on a video) with code 100.
func isUnknownField(err error) bool {
	var g *GraphAPIError
	return errors.As(err, &g) && g.Code == 100 && g.ErrorSubcode == 0 && strings.Contains(strings.ToLower(g.Message), "nonexisting field")
}
