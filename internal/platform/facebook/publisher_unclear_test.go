package facebook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type endless struct{}

func (endless) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}

func graphReply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

// Every request of every flow is refused, cut, unanswered or answered without an id. Only an unclear answer to the last
// request, the one that publishes, may leave it open whether the post is public.
func TestOnlyThePublishingRequestCanBeUnclear(t *testing.T) {
	const good = `{"id":"1","video_id":"77","upload_session_id":"s","start_offset":"3","end_offset":"3","upload_url":"https://rupload.facebook.com/x"}`
	const (
		public  = "public"
		refused = "refused"
		nothing = "nothing public"
		unclear = "unclear"
	)
	media := func(kind string, urls ...string) func(context.Context, *Client) (*PublishOutcome, error) {
		return func(ctx context.Context, c *Client) (*PublishOutcome, error) {
			return c.PublishPost(ctx, "9", "token", &domain.Post{Content: "x", MediaType: kind, MediaURLs: urls})
		}
	}
	for flow, tc := range map[string]struct {
		requests int
		knownID  bool // the id is known before the last answer
		publish  func(context.Context, *Client) (*PublishOutcome, error)
	}{
		"text":  {1, false, media(domain.MediaTypeNone)},
		"photo": {1, false, media(domain.MediaTypeImage, "https://cdn.example/1.jpg")},
		"photo bytes": {1, false, func(ctx context.Context, c *Client) (*PublishOutcome, error) {
			return c.PublishSinglePhotoBytes(ctx, "9", "token", "x", "a.jpg", []byte("abc"))
		}},
		"album": {3, false, media(domain.MediaTypeAlbum, "https://cdn.example/1.jpg", "https://cdn.example/2.jpg")},
		"video": {1, false, media(domain.MediaTypeVideo, "https://cdn.example/1.mp4")},
		"video in chunks": {3, true, func(ctx context.Context, c *Client) (*PublishOutcome, error) {
			return c.PublishVideoChunked(ctx, "9", "token", "x", []byte("abc"), 3)
		}},
		"reel": {3, true, media(domain.MediaTypeReel, "https://cdn.example/1.mp4")},
	} {
		run := func(t *testing.T, at int, fail func(cancel func()) (*http.Response, error)) (string, int) {
			t.Helper()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			n := 0
			client := NewClient("", "").WithHTTPClient(&http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				if r.Body != nil {
					_, _ = io.Copy(io.Discard, r.Body)
				}
				if n++; n == at {
					return fail(cancel)
				}
				if tc.publish != nil && strings.HasSuffix(r.URL.Path, "/videos") && n == 1 && tc.requests == 3 {
					return graphReply(200, `{"video_id":"77","upload_session_id":"s","start_offset":"0","end_offset":"3"}`)
				}
				return graphReply(200, good)
			})})
			outcome, err := tc.publish(ctx, client)
			var refusal domain.PublisherError
			switch {
			case errors.As(err, &refusal):
				return refused, n
			case domain.IsNothingPublic(err):
				return nothing, n
			case err != nil || outcome == nil || outcome.FBPostID == "":
				return unclear, n
			}
			return public, n
		}
		if got, n := run(t, 0, nil); got != public || n != tc.requests {
			t.Fatalf("%s: %s after %d requests, want %d", flow, got, n, tc.requests)
		}
		for at := 1; at <= tc.requests; at++ {
			last := at == tc.requests
			pick := func(isLast, before string) string {
				if last {
					return isLast
				}
				return before
			}
			withoutID := pick(unclear, nothing)
			if (tc.knownID && last) || (tc.knownID && at == 2) { // the answer to an upload carries nothing that is needed
				withoutID = public
			}
			for name, fault := range map[string]struct {
				fail func(cancel func()) (*http.Response, error)
				want string
			}{
				"refused":          {func(func()) (*http.Response, error) { return graphReply(400, `{"error":{"code":100,"message":"no"}}`) }, refused},
				"cut":              {func(cancel func()) (*http.Response, error) { cancel(); return nil, context.Canceled }, pick(unclear, nothing)},
				"connection reset": {func(func()) (*http.Response, error) { return nil, errors.New("connection reset by peer") }, pick(unclear, nothing)},
				"no connection": {func(func()) (*http.Response, error) {
					return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
				}, nothing},
				"answered without id": {func(func()) (*http.Response, error) { return graphReply(200, `{"success":true}`) }, withoutID},
				"answered without end": {func(func()) (*http.Response, error) {
					resp, err := graphReply(200, "")
					resp.Body = io.NopCloser(io.MultiReader(strings.NewReader(strings.TrimSuffix(good, "}")+`,"more":"`), endless{}))
					return resp, err
				}, withoutID},
				"stopped after it": {func(cancel func()) (*http.Response, error) {
					cancel()
					return graphReply(200, good)
				}, pick(public, nothing)},
			} {
				t.Run(fmt.Sprintf("%s/request %d of %d/%s", flow, at, tc.requests, name), func(t *testing.T) {
					if got, _ := run(t, at, fault.fail); got != fault.want {
						t.Fatalf("%s, want %s", got, fault.want)
					}
				})
			}
		}
	}
}

// A host that refuses the connection, over the real network stack.
func TestRefusedConnectionSentNothing(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	_, err := NewClient(gone.URL, "").PublishTextOrLink(t.Context(), "9", "token", "x", "")
	if !domain.IsNothingPublic(err) || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("got %v", err)
	}
}
