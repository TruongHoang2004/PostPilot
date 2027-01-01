package facebook

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

var _ domain.PicturePort = (*PublisherAdapter)(nil)

// PictureURL returns Meta's preview image of a published object: `picture` of a video or reel (the stored
// id is the video id), `full_picture` of a feed post (photo and album posts store the post id).
// The URL is a signed CDN link that expires after a few days, so callers download it right away.
func (c *Client) PictureURL(ctx context.Context, token, objectID, mediaType string) (string, error) {
	field := "full_picture"
	if domain.IsHeavyMedia(mediaType) {
		field = "picture"
	}
	q := url.Values{}
	q.Set("fields", field)
	q.Set("access_token", token)
	res, _, err := c.Get(ctx, objectID, q)
	if err != nil {
		return "", err
	}
	pic, _ := res[field].(string)
	if strings.TrimSpace(pic) == "" {
		return "", errors.New("Meta returned no preview image for " + objectID)
	}
	return pic, nil
}

// FetchImage downloads a public HTTPS image (at most 10 MB) with the same SSRF-safe client as covers.
func (c *Client) FetchImage(ctx context.Context, rawURL string) ([]byte, error) {
	data, _, err := c.fetchCover(ctx, rawURL)
	return data, err
}

// PictureURL implements domain.PicturePort.
func (a *PublisherAdapter) PictureURL(ctx context.Context, accessToken, externalObjectID, mediaType string) (string, error) {
	return a.client.PictureURL(ctx, accessToken, externalObjectID, mediaType)
}
