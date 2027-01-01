package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// This matrix pins what each action on a post does in each status: the answer, the status afterwards, how many posts
// Facebook received and how many jobs were queued. It was first written against the code before runs existed and kept
// what did not change on purpose.

type countingGraph struct{ published int }

func (g *countingGraph) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/feed") {
		g.published++
	}
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"321_654"}`))}, nil
}

func TestPostActionMatrix(t *testing.T) {
	const (
		approval = "post status is %s; cannot be published directly without approval"
		terminal = "post is already in terminal state (%s)"
		queued   = "Post enqueued to priority queue (FAST)"
		done     = "Post published directly successfully"
		anyText  = "*" // the store's own wording, which differs between the two stores
	)
	type want struct {
		code      int
		text      string // of the answer's "error" or "message"
		after     string // "" = unchanged
		published int
		jobs      int
	}
	same := func(code int, format string, statuses ...string) map[string]want {
		out := map[string]want{}
		for _, st := range statuses {
			text := format
			if strings.Contains(format, "%s") {
				text = fmt.Sprintf(format, st)
			}
			out[st] = want{code: code, text: text}
		}
		return out
	}
	merge := func(maps ...map[string]want) map[string]want {
		out := map[string]want{}
		for _, m := range maps {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	const (
		draft, pending, scheduled, inQueue, processing = domain.PostStatusDraft, domain.PostStatusPendingApproval, domain.PostStatusScheduled, domain.PostStatusQueued, domain.PostStatusProcessing
		waiting                                        = domain.PostStatusAwaitingPlatform
		published, failed, cancelled, rejected         = domain.PostStatusPublished, domain.PostStatusFailed, domain.PostStatusCancelled, domain.PostStatusRejected
	)
	notPublishable := merge(same(403, approval, pending, rejected), same(400, terminal, published, cancelled))
	sent := want{code: 200, text: done, after: published, published: 1}
	accepted := want{code: 202, text: queued, after: inQueue, jobs: 1}
	refusedDraft := want{code: 409, text: "a draft cannot be published directly; schedule it or submit it for approval"}
	refusedRunning := want{code: 409, text: "post is already being published"}
	refusedWaiting := want{code: 409, text: "the platform is still processing the post"}

	for _, action := range []struct {
		name, method, path, body string
		cells                    map[string]want
	}{
		{"publish-now sync", "POST", "/publish-now?sync=true", "", merge(notPublishable, map[string]want{
			scheduled: sent, inQueue: sent, failed: sent,
			draft: refusedDraft, processing: refusedRunning, waiting: refusedWaiting,
		})},
		{"publish-now queued", "POST", "/publish-now", "", merge(notPublishable, map[string]want{
			scheduled: accepted, failed: accepted, inQueue: accepted,
			draft: refusedDraft, processing: refusedRunning, waiting: refusedWaiting,
		})},
		{"cancel", "POST", "/cancel", "", merge(
			map[string]want{
				draft: {code: 200, text: "Post schedule cancelled successfully", after: cancelled}, pending: {code: 200, text: "Post schedule cancelled successfully", after: cancelled},
				scheduled: {code: 200, text: "Post schedule cancelled successfully", after: cancelled}, inQueue: {code: 200, text: "Post schedule cancelled successfully", after: cancelled},
				failed: {code: 200, text: "Post schedule cancelled successfully", after: cancelled}, rejected: {code: 200, text: "Post schedule cancelled successfully", after: cancelled},
			}, same(409, anyText, processing, waiting, published, cancelled))},
		{"edit", "PATCH", "", `{"content":"edited"}`, merge(
			same(200, "", draft, pending, scheduled, failed),
			same(409, "post cannot be edited in status %s", inQueue, processing, waiting, published, cancelled, rejected))},
		{"unschedule", "POST", "/unschedule", "", merge(
			map[string]want{
				draft: {code: 200, after: cancelled}, pending: {code: 200, after: cancelled}, scheduled: {code: 200, after: cancelled},
				inQueue: {code: 200, after: cancelled}, failed: {code: 200, after: cancelled}, rejected: {code: 200, after: cancelled},
			}, same(409, "post cannot be unscheduled in status %s", processing, waiting, published, cancelled))},
		{"retry comments", "POST", "/comments/retry", "", merge(
			// These PUBLISHED posts have no platform id, so there is nothing to comment on.
			same(409, "comments can only be retried on a published post", draft, pending, scheduled, inQueue, processing, waiting, failed, cancelled, rejected, published))},
	} {
		if len(action.cells) != 10 {
			t.Fatalf("%s covers %d statuses, want 10", action.name, len(action.cells))
		}
		for status, want := range action.cells {
			t.Run(action.name+"/"+status, func(t *testing.T) {
				s, h, store := setupTestServer(t)
				graph := &countingGraph{}
				s.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: graph}))
				s.processor = worker.NewProcessor(s.cfg, store, s.redis, testCreds(store, s.cipher, s.registry), s.registry, s.notifier, s.logger)
				ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
				ch := facebookChannel(t, s, "")
				post, err := store.CreatePost(ctx, &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: status, ScheduledAt: time.Now().UTC().Add(time.Hour), MaxRetries: 3})
				if err != nil || post.Status != status {
					t.Fatalf("set-up: %v %+v", err, post)
				}

				rec := doJSON(t, s, h, action.method, "/api/v1/posts/"+post.ID+action.path, action.body, "")
				var answer struct{ Error, Message string }
				_ = json.Unmarshal(rec.Body.Bytes(), &answer)
				if rec.Code != want.code || (want.text != anyText && answer.Error+answer.Message != want.text) {
					t.Fatalf("answer %d %s, want %d %q", rec.Code, rec.Body.String(), want.code, want.text)
				}
				after := want.after
				if after == "" {
					after = status
				}
				stored, err := store.GetPostByID(ctx, post.ID)
				if err != nil || stored.Status != after {
					t.Fatalf("post is %+v (%v), want %s", stored, err, after)
				}
				jobs, err := s.redis.QueueDepth(ctx, domain.QueueTierFast)
				if err != nil || int(jobs) != want.jobs || graph.published != want.published {
					t.Fatalf("%d jobs (%v) and %d publications, want %d and %d", jobs, err, graph.published, want.jobs, want.published)
				}
			})
		}
	}
}
