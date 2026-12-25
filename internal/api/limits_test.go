package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// limitedPlatform is a Facebook with limits, one of them for every workspace.
type limitedPlatform struct {
	*laterPlatform
	ends time.Time
}

func (p *limitedPlatform) Describe() domain.PlatformDescriptor {
	d := p.laterPlatform.Describe()
	d.HasLimits = true
	return d
}

func (p *limitedPlatform) WorkspaceShare(time.Time) (int, string, time.Time) {
	return 2, "today", p.ends
}

func newLimitsFixture(t *testing.T) (*publishFixture, *limitedPlatform) {
	t.Helper()
	f := newPublishFixture(t, graphOK, nil)
	adapter := facebook.NewPublisherAdapter(facebook.NewClient("https://graph.facebook.com", "v20.0"))
	p := &limitedPlatform{&laterPlatform{PublisherAdapter: adapter, answer: domain.PublishResult{ExternalPostID: "321_9"}}, time.Unix(time.Now().Add(3*time.Hour).Unix(), 0).UTC()}
	registry, err := domain.NewPublisherRegistry(p)
	if err != nil {
		t.Fatal(err)
	}
	f.registry = registry
	f.processor = worker.NewProcessor(f.cfg, f.store, f.redis, testCreds(f.store, f.cipher, registry), registry, f.notifier, f.logger).WithLimits(worker.APILimits())
	return f, p
}

func (f *publishFixture) publishNow(t *testing.T, id, query string) (int, map[string]any) {
	t.Helper()
	rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+id+"/publish-now?sync=true"+query, "", "")
	var got map[string]any
	decode(t, rec, &got)
	return rec.Code, got
}

func row(t *testing.T, post *domain.Post) string {
	t.Helper()
	raw, err := json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + post.PublishRun
}

// Publish-now does not touch a post that its platform would not take: the answer says why and until when. A limit of the
// post's own channel is tried again, because the person may have removed the cause.
func TestPublishNowAtALimit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, f *publishFixture, ends time.Time)
		refused string // the reason
	}{
		{"the platform", func(t *testing.T, f *publishFixture, ends time.Time) {
			if err := f.redis.Hold(f.ctx, "platform:FACEBOOK", redis.Hold{Until: ends, Reason: "đã hết lượt hôm nay"}); err != nil {
				t.Fatal(err)
			}
		}, "đã hết lượt hôm nay"},
		{"the share of the workspace", func(t *testing.T, f *publishFixture, _ time.Time) {
			for range 2 {
				if _, err := f.redis.TakeShare(f.ctx, "FACEBOOK:today:"+domain.DefaultOrganizationID, 100, time.Hour); err != nil {
					t.Fatal(err)
				}
			}
		}, "workspace đã dùng hết lượt đăng Facebook hôm nay"},
		{"the channel", func(t *testing.T, f *publishFixture, ends time.Time) {
			if err := f.redis.Hold(f.ctx, "channel:"+f.channel.ID, redis.Hold{Until: ends}); err != nil {
				t.Fatal(err)
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := newLimitsFixture(t)
			post := f.post(t, domain.PostStatusScheduled)
			tc.arrange(t, f, p.ends)
			before := row(t, f.read(t, post.ID))
			code, got := f.publishNow(t, post.ID, "")
			if tc.refused == "" {
				if code != http.StatusOK || len(p.requests) != 1 {
					t.Fatalf("%d %v after %d calls", code, got, len(p.requests))
				}
				return
			}
			if code != http.StatusConflict || got["reason"] != tc.refused || got["waiting_until"] != p.ends.Format(time.RFC3339) ||
				got["error"] != "the platform takes no further post until "+p.ends.Format(time.RFC3339) || got["publication_unconfirmed"] != false || len(p.requests) != 0 {
				t.Fatalf("%d %v after %d calls", code, got, len(p.requests))
			}
			if after := row(t, f.read(t, post.ID)); after != before {
				t.Fatalf("the refusal has changed the post\n got %s\nwant %s", after, before)
			}
		})
	}
}

// The posts of a platform without limits, today Facebook, are published whatever stands in Redis about a hold.
func TestPublishNowWithoutLimits(t *testing.T) {
	f := newPublishFixture(t, graphOK, nil)
	for _, name := range []string{"platform:FACEBOOK", "channel:" + f.channel.ID} {
		if err := f.redis.Hold(f.ctx, name, redis.Hold{Until: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	if code, got := f.publishNow(t, f.post(t, domain.PostStatusScheduled).ID, ""); code != http.StatusOK || f.sent != 1 {
		t.Fatalf("%d %v after %d requests", code, got, f.sent)
	}
}

// A publication the platform does not confirm is asked about again, or, if the person says so, the worker may give it up.
// One that was interrupted goes on whatever the person says: nothing is known about it yet.
func TestResendOfAnOpenPublication(t *testing.T) {
	for _, tc := range []struct {
		name, message, query string
		anew                 bool
	}{
		{"not confirmed", domain.NotConfirmedMessage, "", false},
		{"not confirmed, sent again", domain.NotConfirmedMessage, "&resend=true", true},
		{"refused, sent again", domain.NotConfirmedBecause("refused (400)"), "&resend=true", true},
		{"interrupted, sent again", domain.RecoveredOpenMessage, "&resend=true", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, p := newLimitsFixture(t)
			p.answer = domain.PublishResult{Pending: true}
			post := f.post(t, domain.PostStatusScheduled)
			if code, got := f.publishNow(t, post.ID, ""); code != http.StatusAccepted {
				t.Fatalf("set-up: %d %v", code, got)
			}
			open := f.read(t, post.ID)
			if err := f.store.MarkPostFailedOrRetry(f.ctx, open.ID, open.PublishRun, domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: tc.message}); err != nil {
				t.Fatal(err)
			}
			var shown struct{ Post map[string]any }
			decode(t, doJSON(t, f.Server, f.h, "GET", "/api/v1/posts/"+post.ID, "", ""), &shown)
			if state, ok := shown.Post["publication_state"]; ok != (tc.message != domain.RecoveredOpenMessage) || ok && state != "NOT_CONFIRMED" {
				t.Fatalf("clients read %v", shown.Post)
			}
			p.answer = domain.PublishResult{ExternalPostID: "321_9"}
			code, got := f.publishNow(t, post.ID, tc.query)
			if !tc.anew { // asked in this process, with the result as the answer
				if code != http.StatusOK || len(p.requests) != 2 || len(p.requests[1].Handle) == 0 || len(f.resends(t)) != 0 {
					t.Fatalf("%d %v after %d calls", code, got, len(p.requests))
				}
				if got := f.read(t, post.ID); got.Status != domain.PostStatusPublished || got.Unconfirmed() {
					t.Fatalf("stored %+v", got)
				}
				return
			}
			if code != http.StatusAccepted || len(p.requests) != 1 {
				t.Fatalf("%d %v after %d calls", code, got, len(p.requests))
			}
			// Nothing is forgotten here: the worker asks first.
			queued := f.read(t, post.ID)
			if queued.Status != domain.PostStatusQueued || !queued.HasPublishHandle() || queued.OutcomeUnknown || queued.PublicationState() != domain.PublicationNotConfirmed {
				t.Fatalf("stored %+v", queued)
			}
			if code, got := f.publishNow(t, post.ID, tc.query); code != http.StatusConflict || got["error"] != "the platform is about to be asked about the post; send it again if it does not confirm" {
				t.Fatalf("once more: %d %v", code, got)
			}
			job, err := f.redis.DequeuePublishJob(f.ctx, queued.QueueTier, 1)
			if err != nil || !job.Anew || !job.Fits(queued) {
				t.Fatalf("job %+v, %v", job, err)
			}
			if got := f.resends(t); len(got) != 1 || string(got[0].Details) != `{"previous_status":"FAILED","publication_unconfirmed":true}` {
				t.Fatalf("audit log %+v", got)
			}
			if code, got := f.publishNow(t, post.ID, ""); code != http.StatusOK && code != http.StatusAccepted {
				t.Fatalf("asked meanwhile: %d %v", code, got)
			}
		})
	}
}

// While the platform is held no other publication could start: the person hears it at once. A question can be asked.
func TestResendAtALimit(t *testing.T) {
	f, p := newLimitsFixture(t)
	p.answer = domain.PublishResult{Pending: true}
	post := f.post(t, domain.PostStatusScheduled)
	f.publishNow(t, post.ID, "")
	open := f.read(t, post.ID)
	if err := f.store.MarkPostFailedOrRetry(f.ctx, open.ID, open.PublishRun, domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: domain.NotConfirmedMessage}); err != nil {
		t.Fatal(err)
	}
	if err := f.redis.Hold(f.ctx, "platform:FACEBOOK", redis.Hold{Until: p.ends}); err != nil {
		t.Fatal(err)
	}
	before := row(t, f.read(t, post.ID))
	if code, got := f.publishNow(t, post.ID, "&resend=true"); code != http.StatusConflict || got["waiting_until"] != p.ends.Format(time.RFC3339) || got["publication_unconfirmed"] != true {
		t.Fatalf("%d %v", code, got)
	}
	if after := row(t, f.read(t, post.ID)); after != before || len(p.requests) != 1 || len(f.resends(t)) != 0 {
		t.Fatalf("the refusal has changed the post\n got %s\nwant %s", after, before)
	}
	p.answer = domain.PublishResult{ExternalPostID: "321_9"}
	if code, got := f.publishNow(t, post.ID, ""); code != http.StatusOK || len(p.requests) != 2 {
		t.Fatalf("asked: %d %v", code, got)
	}
}

// A question sends nothing: the post keeps the time by which people look for it on the platform. Sent again, it is due now.
func TestAskedPostKeepsItsTime(t *testing.T) {
	for query, moved := range map[string]bool{"": false, "&resend=true": true} {
		f, p := newLimitsFixture(t)
		p.answer = domain.PublishResult{Pending: true}
		post := f.post(t, domain.PostStatusScheduled)
		f.publishNow(t, post.ID, "")
		open := f.read(t, post.ID)
		if err := f.store.MarkPostFailedOrRetry(f.ctx, open.ID, open.PublishRun, domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: domain.NotConfirmedMessage}); err != nil {
			t.Fatal(err)
		}
		due := f.read(t, post.ID).ScheduledAt
		f.publishNow(t, post.ID, query)
		after := f.read(t, post.ID)
		if after.PublishRun == "ended" || !after.MayGiveUp() || after.ScheduledAt.Equal(due) == moved || moved && time.Since(after.ScheduledAt) > time.Minute {
			t.Errorf("%q: due %s, before %s: %s", query, after.ScheduledAt, due, row(t, after))
		}
	}
}

func TestQueueDepths(t *testing.T) {
	f, _ := newLimitsFixture(t)
	want := map[string]float64{"fast_queue_depth": 1, "heavy_queue_depth": 2, "upload_queue_depth": 3}
	for tier, jobs := range map[string]float64{domain.QueueTierFast: 1, domain.QueueTierHeavy: 2, domain.QueueTierUpload: 3} {
		for range int(jobs) {
			if err := f.redis.EnqueuePublishJob(f.ctx, domain.PublishJobPayload{PostID: "p", QueueTier: tier}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, path := range []string{"/healthz", "/api/v1/stats"} {
		var got map[string]any
		decode(t, doJSON(t, f.Server, f.h, "GET", path, "", ""), &got)
		for name, jobs := range want {
			if got[name] != jobs {
				t.Errorf("%s: %s is %v, want %v", path, name, got[name], jobs)
			}
		}
	}
}

// Clients see that a post waits, and until when, wherever they read it.
func TestWaitingPostInAnswers(t *testing.T) {
	f, _ := newLimitsFixture(t)
	next := time.Unix(time.Now().Add(5*time.Hour).Unix(), 0).UTC()
	end := func(failure domain.RunFailure) *domain.Post {
		post := f.post(t, domain.PostStatusQueued)
		if err := f.store.MarkPostFailedOrRetry(context.WithoutCancel(f.ctx), post.ID, post.PublishRun, failure); err != nil {
			t.Fatal(err)
		}
		return post
	}
	waits := end(domain.RunFailure{NextRetryAt: &next, Code: domain.ErrorCodeLimited})
	fails := end(domain.RunFailure{NextRetryAt: &next, Code: 2})
	var list struct{ Posts []map[string]any }
	decode(t, doJSON(t, f.Server, f.h, "GET", "/api/v1/posts", "", ""), &list)
	if len(list.Posts) != 2 {
		t.Fatalf("%d posts", len(list.Posts))
	}
	for _, post := range list.Posts {
		until, shown := post["waiting_until"]
		if post["id"] == waits.ID && until != next.Format(time.RFC3339) || post["id"] == fails.ID && shown {
			t.Errorf("waiting_until %v of %v", until, post)
		}
	}
	var stats domain.SystemStats
	decode(t, doJSON(t, f.Server, f.h, "GET", "/api/v1/stats", "", ""), &stats)
	if stats.ScheduledPosts != 1 || stats.FailedPosts != 1 {
		t.Fatalf("%+v", stats)
	}
}
