package facebook

import (
	"context"
	"errors"
	"fmt"
	"net/url"
)

// CreateComment posts a comment as the Page under a published object via `POST /{object_id}/comments`.
// objectID is the id returned by publishing (a feed post id "{page}_{post}", a photo id or a video id).
// Requires the `pages_manage_engagement` permission on the Page token.
func (c *Client) CreateComment(ctx context.Context, objectID, token, message, photoURL string) (string, StepExecutionLog, error) {
	step := StepExecutionLog{Action: "POST_FIRST_COMMENT", RequestSummary: fmt.Sprintf("POST /%s/comments (len=%d photo=%v)", objectID, len(message), photoURL != "")}
	if objectID == "" || (message == "" && photoURL == "") {
		step.Error = errors.New("object id and a comment message or photo are required")
		return "", step, step.Error
	}
	form := url.Values{}
	if message != "" {
		form.Set("message", message)
	}
	if photoURL != "" {
		form.Set("attachment_url", photoURL)
	}
	form.Set("access_token", token)
	res, metrics, err := c.PostForm(ctx, fmt.Sprintf("%s/comments", objectID), form)
	step.Metrics, step.Error = metrics, err
	if err != nil {
		return "", step, err
	}
	id := extractFBID(res)
	if id == "" {
		step.Error = errors.New("missing comment id in response")
		return "", step, step.Error
	}
	return id, step, nil
}
