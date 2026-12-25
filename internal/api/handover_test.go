package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// ownerPlatform keeps a post until the owner of the account posts it there, unless the options say otherwise.
type ownerPlatform struct{ *limitedPlatform }

func (ownerPlatform) OwnerPublishes(options json.RawMessage) bool {
	return !strings.Contains(string(options), "direct")
}

func newOwnerFixture(t *testing.T) *publishFixture {
	t.Helper()
	f, limited := newLimitsFixture(t)
	registry, err := domain.NewPublisherRegistry(ownerPlatform{limited})
	if err != nil {
		t.Fatal(err)
	}
	limited.answer = domain.PublishResult{Pending: true}
	f.registry = registry
	f.processor = worker.NewProcessor(f.cfg, f.store, f.redis, testCreds(f.store, f.cipher, registry), registry, f.notifier, f.logger).WithLimits(worker.APILimits())
	return f
}

// awaiting is a post that its platform has taken.
func (f *publishFixture) awaiting(t *testing.T, options string) *domain.Post {
	t.Helper()
	post, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusScheduled,
		ScheduledAt: time.Now().UTC().Add(time.Hour), MaxRetries: 3, PlatformOptions: domain.PlatformOptions{domain.PlatformFacebook: json.RawMessage(options)}})
	if err != nil {
		t.Fatal(err)
	}
	if code, got := f.publishNow(t, post.ID, ""); code != http.StatusAccepted {
		t.Fatalf("set-up: %d %v", code, got)
	}
	return f.read(t, post.ID)
}

// A post that waits for the owner of its account can be cancelled. One that its platform publishes by itself cannot: it
// may be public before anybody knows.
func TestCancelAPostThatWaitsForItsOwner(t *testing.T) {
	for _, tc := range []struct {
		name, options string
		arrange       func(f *publishFixture, post *domain.Post) error
		cancelled     bool
	}{
		{"on its way", `{"mode":"inbox"}`, nil, true},
		{"handed over", `{"mode":"inbox"}`, func(f *publishFixture, post *domain.Post) error {
			return f.store.MarkPostHandedOver(f.ctx, post.ID, post.PublishRun)
		}, true},
		{"not posted within a day", `{"mode":"inbox"}`, func(f *publishFixture, post *domain.Post) error {
			return f.store.MarkPostFailedOrRetry(f.ctx, post.ID, post.PublishRun, domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: domain.NotPostedMessage})
		}, true},
		{"published by the platform", `{"mode":"direct"}`, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOwnerFixture(t)
			post := f.awaiting(t, tc.options)
			if tc.arrange != nil {
				if err := tc.arrange(f, post); err != nil {
					t.Fatal(err)
				}
			}
			before := f.read(t, post.ID)
			rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/cancel", "", "")
			after := f.read(t, post.ID)
			logs, err := f.store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 10)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.cancelled {
				if rec.Code != http.StatusConflict || row(t, after) != row(t, before) || len(logs) != 0 {
					t.Fatalf("%d %s, stored %+v, %d entries", rec.Code, rec.Body, after, len(logs))
				}
				return
			}
			if rec.Code != http.StatusOK || after.Status != domain.PostStatusCancelled || after.HasPublishHandle() || after.PublicationState() != "" {
				t.Fatalf("%d %s, stored %+v", rec.Code, rec.Body, after)
			}
			if len(logs) != 1 || logs[0].Action != "POST_CANCEL" || logs[0].EntityID != post.ID || !strings.Contains(string(logs[0].Details), `"previous_status":"`+before.Status+`"`) {
				t.Fatalf("audit log %+v", logs)
			}
		})
	}
}

// changedStore changes the post between the moment it is read and the moment it is cancelled.
type changedStore struct {
	database.Store
	change func()
}

func (s changedStore) CancelAwaitingPost(ctx context.Context, id, run string) error {
	s.change()
	return s.Store.CancelAwaitingPost(ctx, id, run)
}

// The owner posts the video in the moment somebody cancels it: the post is published, and nobody reads that it was cancelled.
func TestCancelAPostThatIsJustPosted(t *testing.T) {
	f := newOwnerFixture(t)
	post := f.awaiting(t, `{"mode":"inbox"}`)
	store := f.store
	f.Server.store = changedStore{store, func() {
		if _, err := store.MarkPostPublished(f.ctx, post.ID, domain.Publication{Run: post.PublishRun, ExternalPostID: "7400000000000000001"}); err != nil {
			t.Error(err)
		}
	}}
	rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/cancel", "", "")
	logs, err := store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 10)
	if got := f.read(t, post.ID); err != nil || rec.Code != http.StatusConflict || got.Status != domain.PostStatusPublished || len(logs) != 0 {
		t.Fatalf("%d %s, stored %+v, %d entries, %v", rec.Code, rec.Body, got, len(logs), err)
	}
}
