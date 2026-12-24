package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/mcp"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// graphScript answers the publishing request of a Facebook post.
type graphScript func(*http.Request) (*http.Response, error)

func (g graphScript) RoundTrip(r *http.Request) (*http.Response, error) { return g(r) }

func graphOK(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"id":"321_654"}`))}, nil
}

type publishFixture struct {
	*Server
	h       http.Handler
	store   database.Store
	ctx     context.Context
	channel *domain.Channel
	sent    int
}

func newPublishFixture(t *testing.T, graph graphScript, change func(*worker.Limits)) *publishFixture {
	t.Helper()
	s, h, store := setupTestServer(t)
	f := &publishFixture{Server: s, h: h, store: store, ctx: domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())}
	count := graphScript(func(r *http.Request) (*http.Response, error) { f.sent++; return graph(r) })
	s.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: count}))
	limits := worker.APILimits()
	limits.CommentDelays = []time.Duration{0}
	if change != nil {
		change(&limits)
	}
	s.processor = worker.NewProcessor(s.cfg, store, s.redis, testCreds(store, s.cipher, s.registry), s.registry, s.notifier, s.logger).WithLimits(limits)
	f.channel = facebookChannel(t, s, "")
	return f
}

func (f *publishFixture) post(t *testing.T, status string) *domain.Post {
	t.Helper()
	post, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: status, ScheduledAt: time.Now().UTC().Add(time.Hour), MaxRetries: 3})
	if err != nil {
		t.Fatal(err)
	}
	return post
}

// unconfirmed is a post whose publishing request got no clear answer.
func (f *publishFixture) unconfirmed(t *testing.T) *domain.Post {
	t.Helper()
	post := f.post(t, domain.PostStatusQueued)
	if err := f.store.MarkPostFailedOrRetry(f.ctx, post.ID, post.PublishRun, domain.RunFailure{RetryCount: 1, OutcomeUnknown: true, Message: "outcome unknown: test"}); err != nil {
		t.Fatal(err)
	}
	return f.read(t, post.ID)
}

func (f *publishFixture) read(t *testing.T, id string) *domain.Post {
	t.Helper()
	post, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return post
}

// tool calls a tool of the MCP server, which calls the API like a client of its own.
func (f *publishFixture) tool(t *testing.T, token, name string, args map[string]any) string {
	t.Helper()
	client := mcp.NewTokenClient("http://postpilot.internal", token, domain.DefaultOrganizationID, handlerTransport{h: f.h})
	server := mcp.NewServer(client, false, slog.New(slog.DiscardHandler))
	line, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	var out bytes.Buffer
	if err := server.Serve(t.Context(), bytes.NewReader(append(line, '\n')), &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

type publishAnswer struct {
	Error, Message string
	Unconfirmed    *bool `json:"publication_unconfirmed"`
	Post           *struct {
		Status      string
		Unconfirmed bool `json:"publication_unconfirmed"`
	}
}

// T15: the answers of a request that waits for the result.
func TestSyncPublishAnswers(t *testing.T) {
	refuse := graphScript(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":100,"message":"no"}}`))}, nil
	})
	lost := graphScript(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset") })
	for name, tc := range map[string]struct {
		graph   graphScript
		arrange func(t *testing.T, f *publishFixture) *domain.Post
		query   string
		code    int
		text    string
		status  string
		unknown bool
		sent    int
	}{
		"published": {graph: graphOK, code: 200, text: "Post published directly successfully", status: domain.PostStatusPublished, sent: 1},
		"refused by the platform": {graph: refuse, code: 502, status: domain.PostStatusFailed, sent: 1,
			text: "meta graph api error (http=400, code=100, subcode=0, type=, trace=): no"},
		"no clear answer": {graph: lost, code: 502, text: `Post "https://graph.facebook.com/v20.0/321/feed": connection reset`, status: domain.PostStatusFailed, unknown: true, sent: 1},
		"unconfirmed": {graph: graphOK, arrange: func(t *testing.T, f *publishFixture) *domain.Post { return f.unconfirmed(t) },
			code: 409, text: "post may already be public; check the channel, then use resend=true to send it again", status: domain.PostStatusFailed, unknown: true},
		"unconfirmed, sent again": {graph: graphOK, arrange: func(t *testing.T, f *publishFixture) *domain.Post { return f.unconfirmed(t) }, query: "&resend=true",
			code: 200, text: "Post published directly successfully", status: domain.PostStatusPublished, sent: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPublishFixture(t, tc.graph, nil)
			post := (*domain.Post)(nil)
			if tc.arrange != nil {
				post = tc.arrange(t, f)
			} else {
				post = f.post(t, domain.PostStatusScheduled)
			}
			rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true"+tc.query, "", "")
			var got publishAnswer
			decode(t, rec, &got)
			if rec.Code != tc.code || got.Error+got.Message != tc.text || f.sent != tc.sent {
				t.Fatalf("%d %s after %d requests", rec.Code, rec.Body.String(), f.sent)
			}
			stored := f.read(t, post.ID)
			if stored.Status != tc.status || stored.Unconfirmed() != tc.unknown {
				t.Fatalf("stored %+v", stored)
			}
			if got.Post != nil && (got.Post.Status != tc.status || got.Post.Unconfirmed != tc.unknown) {
				t.Fatalf("answered %+v", got.Post)
			}
			if tc.code >= 409 && (got.Unconfirmed == nil || *got.Unconfirmed != tc.unknown) {
				t.Fatalf("the client cannot tell why: %s", rec.Body.String())
			}
		})
	}

	t.Run("still running, then it ends without the client", func(t *testing.T) {
		answer := make(chan struct{})
		f := newPublishFixture(t, func(r *http.Request) (*http.Response, error) {
			select {
			case <-answer:
				return graphOK(r)
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}, func(l *worker.Limits) { l.DirectWait = 20 * time.Millisecond })
		post := f.post(t, domain.PostStatusScheduled)
		rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
		var got publishAnswer
		decode(t, rec, &got)
		if rec.Code != 202 || got.Message != "Post is still being published" || got.Post.Status != domain.PostStatusProcessing {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		rec = doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
		if rec.Code != 409 {
			t.Fatalf("a second click got %d %s", rec.Code, rec.Body.String())
		}
		close(answer)
		f.processor.Stop()
		if p := f.read(t, post.ID); p.Status != domain.PostStatusPublished {
			t.Fatalf("stored %+v", p)
		}
	})
	t.Run("the client leaves", func(t *testing.T) {
		sending, answer := make(chan struct{}), make(chan struct{})
		f := newPublishFixture(t, func(r *http.Request) (*http.Response, error) {
			close(sending)
			select {
			case <-answer:
				return graphOK(r)
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}, nil)
		post := f.post(t, domain.PostStatusScheduled)
		ctx, leave := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", nil)
		authenticateTestRole(t, f.Server, req, "OWNER", "")
		done := make(chan struct{})
		go func() { defer close(done); f.h.ServeHTTP(httptest.NewRecorder(), req) }()
		<-sending
		leave()
		<-done
		close(answer)
		f.processor.Stop()
		if p := f.read(t, post.ID); p.Status != domain.PostStatusPublished {
			t.Fatalf("stored %+v", p)
		}
	})
	t.Run("no free slot", func(t *testing.T) {
		f := newPublishFixture(t, graphOK, func(l *worker.Limits) { l.DirectRuns = 0 })
		post := f.post(t, domain.PostStatusScheduled)
		rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
		job, err := f.redis.DequeuePublishJob(f.ctx, domain.QueueTierFast, 0)
		if rec.Code != 202 || err != nil || !job.Fits(f.read(t, post.ID)) || f.sent != 0 {
			t.Fatalf("%d %s, job %+v %v", rec.Code, rec.Body.String(), job, err)
		}
	})
	for name, unreadable := range map[string]bool{"published, but not stored": false, "published, then the database is gone": true} {
		t.Run(name, func(t *testing.T) {
			f := newPublishFixture(t, graphOK, nil)
			post := f.post(t, domain.PostStatusScheduled)
			store := &readOnlyStore{Store: f.store, unreadable: unreadable}
			f.Server.store = store
			limits := worker.APILimits()
			limits.Outcome = 100 * time.Millisecond
			f.processor = worker.NewProcessor(f.cfg, store, f.redis, testCreds(f.store, f.cipher, f.registry), f.registry, f.notifier, f.logger).WithLimits(limits)
			rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
			var got publishAnswer
			decode(t, rec, &got)
			if rec.Code != 502 || got.Error != "the result of publishing could not be recorded" || got.Unconfirmed == nil || !*got.Unconfirmed || f.sent != 1 {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
		})
	}
	t.Run("published and stored, but the store never says so", func(t *testing.T) {
		f := newPublishFixture(t, graphOK, nil)
		post := f.post(t, domain.PostStatusScheduled)
		store := silentStore{f.store}
		f.Server.store = store
		limits := worker.APILimits()
		limits.Outcome = 100 * time.Millisecond
		f.processor = worker.NewProcessor(f.cfg, store, f.redis, testCreds(f.store, f.cipher, f.registry), f.registry, f.notifier, f.logger).WithLimits(limits)
		rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
		var got publishAnswer
		decode(t, rec, &got)
		if rec.Code != 200 || got.Error != "" || got.Post.Status != domain.PostStatusPublished || f.sent != 1 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("someone else started it", func(t *testing.T) {
		f := newPublishFixture(t, graphOK, nil)
		post := f.post(t, domain.PostStatusScheduled)
		f.Server.store = startedMeanwhile{f.store}
		f.processor = worker.NewProcessor(f.cfg, f.Server.store, f.redis, testCreds(f.store, f.cipher, f.registry), f.registry, f.notifier, f.logger)
		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(f.ctx, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", nil)
		authenticateTestRole(t, f.Server, req, "OWNER", "")
		f.h.ServeHTTP(rec, req)
		if rec.Code != 409 || !strings.Contains(rec.Body.String(), "post was started or changed by someone else") || f.sent != 0 {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	})
}

// laterPlatform is a Facebook that finishes a publication later.
type laterPlatform struct {
	*facebook.PublisherAdapter
	requests []domain.PublishRequest
	answer   domain.PublishResult
}

func (p *laterPlatform) Publish(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	p.requests = append(p.requests, req)
	if len(req.Handle) == 0 {
		if err := req.SaveHandle(domain.PublishHandle{"publish_id": "secret-1"}); err != nil {
			return nil, err
		}
	}
	answer := p.answer
	return &answer, nil
}

// T15 and T8 for a platform that finishes later: the request ends while the platform works; a failed post with an open
// publication goes on without a question, because it cannot be posted twice.
func TestPublishNowOnAPlatformThatFinishesLater(t *testing.T) {
	f := newPublishFixture(t, graphOK, nil)
	later := &laterPlatform{PublisherAdapter: facebook.NewPublisherAdapter(facebook.NewClient("https://graph.facebook.com", "v20.0")), answer: domain.PublishResult{Pending: true}}
	registry, err := domain.NewPublisherRegistry(later)
	if err != nil {
		t.Fatal(err)
	}
	f.registry = registry
	f.processor = worker.NewProcessor(f.cfg, f.store, f.redis, testCreds(f.store, f.cipher, registry), registry, f.notifier, f.logger).WithLimits(worker.APILimits())
	publish := func(id, query string) (int, publishAnswer, string) {
		t.Helper()
		rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+id+"/publish-now"+query, "", "")
		var got publishAnswer
		decode(t, rec, &got)
		if strings.Contains(rec.Body.String(), "secret-1") || strings.Contains(rec.Body.String(), "handle") {
			t.Fatalf("the answer speaks about the handle: %s", rec.Body.String())
		}
		return rec.Code, got, rec.Body.String()
	}
	post := f.post(t, domain.PostStatusScheduled)
	if code, got, body := publish(post.ID, "?sync=true"); code != 202 || got.Message != "The platform is still processing the post" || got.Post.Status != domain.PostStatusAwaitingPlatform || got.Post.Unconfirmed {
		t.Fatalf("%d %s", code, body)
	}
	for _, query := range []string{"", "?sync=true", "?sync=true&resend=true"} {
		if code, got, body := publish(post.ID, query); code != 409 || got.Error != "the platform is still processing the post" || len(later.requests) != 1 {
			t.Fatalf("%q: %d %s", query, code, body)
		}
	}

	approver := memberWithRoles(t, f.Server, f.store, "approver@later.test", map[string]domain.GroupRole{f.channel.ID: domain.GroupRoleApprover})
	for name, args := range map[string]map[string]any{
		"update_post": {"id": post.ID, "content": "new"}, "unschedule_post": {"id": post.ID}, "cancel_post": {"id": post.ID}, "publish_now": {"id": post.ID, "confirm": true},
	} {
		if out := f.tool(t, approver, name, args); !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "HTTP 409") || f.read(t, post.ID).Status != domain.PostStatusAwaitingPlatform {
			t.Errorf("MCP %s: %s", name, out)
		}
	}
	second := f.post(t, domain.PostStatusScheduled)
	if out := f.tool(t, approver, "publish_now", map[string]any{"id": second.ID, "confirm": true, "sync": true}); strings.Contains(out, `"isError":true`) || !strings.Contains(out, domain.PostStatusAwaitingPlatform) || strings.Contains(out, "secret-1") {
		t.Errorf("MCP publish_now of another post: %s", out)
	}
	if out := f.tool(t, approver, "list_posts", map[string]any{"status": domain.PostStatusAwaitingPlatform}); !strings.Contains(out, post.ID) || !strings.Contains(out, second.ID) {
		t.Errorf("MCP list_posts: %s", out)
	}
	later.requests = later.requests[:1]

	open := f.read(t, post.ID)
	if err := f.store.MarkPostFailedOrRetry(f.ctx, open.ID, open.PublishRun, domain.RunFailure{NewRun: "ended", RetryCount: 3, Message: "outcome unknown: not confirmed within 24 hours"}); err != nil {
		t.Fatal(err)
	}
	if p := f.read(t, post.ID); !p.Unconfirmed() || !p.HasPublishHandle() {
		t.Fatalf("set-up: %+v", p)
	}
	for method, path := range map[string]string{"PATCH": "", "POST": "/unschedule"} {
		if rec := doJSON(t, f.Server, f.h, method, "/api/v1/posts/"+post.ID+path, `{"content":"new"}`, ""); rec.Code != 409 || !f.read(t, post.ID).HasPublishHandle() {
			t.Fatalf("%s%s: %d %s", method, path, rec.Code, rec.Body.String())
		}
	}
	later.answer = domain.PublishResult{ExternalPostID: "321_9"}
	if code, got, body := publish(post.ID, "?sync=true"); code != 200 || got.Post.Status != domain.PostStatusPublished {
		t.Fatalf("%d %s", code, body)
	}
	if len(later.requests) != 2 || later.requests[1].Handle["publish_id"] != "secret-1" {
		t.Fatalf("the run did not go on with the open publication: %+v", later.requests)
	}
	if p := f.read(t, post.ID); p.HasPublishHandle() || p.Unconfirmed() {
		t.Fatalf("stored %+v", p)
	}
	if got := f.resends(t); len(got) != 0 {
		t.Fatalf("an open publication that goes on is not sent again: %+v", got)
	}
}

// resends are the audit entries of posts that were sent again although they may be public.
func (f *publishFixture) resends(t *testing.T) (found []domain.AuditLog) {
	t.Helper()
	logs, err := f.store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range logs {
		if entry.Action == "POST_RESEND" {
			found = append(found, entry)
		}
	}
	return found
}

// auditStore ends the request once the post is queued but not read back yet, and can refuse audit entries.
type auditStore struct {
	database.Store
	leave  context.CancelFunc
	refuse bool
}

func (s auditStore) QueuePost(ctx context.Context, id, run string, now time.Time) (*domain.Post, error) {
	post, err := s.Store.QueuePost(ctx, id, run, now)
	s.leave()
	return post, errors.Join(err, ctx.Err())
}

func (s auditStore) InsertAuditLog(ctx context.Context, entry *domain.AuditLog) error {
	if s.refuse {
		return errors.New("audit_logs is not writable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.InsertAuditLog(ctx, entry)
}

// A resend can put a post on the page twice, so the history says who asked for it: once per resend, and only then.
func TestAResendIsInTheAuditLog(t *testing.T) {
	publish := func(t *testing.T, f *publishFixture, ctx context.Context, id, query string) *httptest.ResponseRecorder {
		t.Helper()
		rec, req := httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "POST", "/api/v1/posts/"+id+"/publish-now"+query, nil)
		authenticateTestRole(t, f.Server, req, "OWNER", "")
		f.h.ServeHTTP(rec, req)
		return rec
	}
	t.Run("one entry for the click that queues it", func(t *testing.T) {
		f := newPublishFixture(t, graphOK, nil)
		post := f.unconfirmed(t)
		if rec := publish(t, f, t.Context(), post.ID, ""); rec.Code != 409 || len(f.resends(t)) != 0 {
			t.Fatalf("refused: %d %s, %+v", rec.Code, rec.Body.String(), f.resends(t))
		}
		for click := range 2 { // the second one pushes the job of the same run
			if rec := publish(t, f, t.Context(), post.ID, "?resend=true"); rec.Code != 202 {
				t.Fatalf("click %d: %d %s", click, rec.Code, rec.Body.String())
			}
			got := f.resends(t)
			if len(got) != 1 || got[0].EntityType != "POST" || got[0].EntityID != post.ID || got[0].UserID == nil || *got[0].UserID == "" ||
				string(got[0].Details) != `{"previous_status":"FAILED","publication_unconfirmed":true}` {
				t.Fatalf("click %d: %+v", click, got)
			}
		}
	})
	t.Run("none for a post that is not in doubt", func(t *testing.T) {
		f := newPublishFixture(t, graphOK, nil)
		if rec := publish(t, f, t.Context(), f.post(t, domain.PostStatusScheduled).ID, "?resend=true"); rec.Code != 202 || len(f.resends(t)) != 0 {
			t.Fatalf("%d %s, %+v", rec.Code, rec.Body.String(), f.resends(t))
		}
	})
	for name, refuse := range map[string]bool{"the client has gone": false, "the entry cannot be written": true} {
		t.Run(name, func(t *testing.T) {
			f := newPublishFixture(t, graphOK, nil)
			post := f.unconfirmed(t)
			ctx, leave := context.WithCancel(t.Context())
			f.Server.store = auditStore{Store: f.store, leave: leave, refuse: refuse}
			publish(t, f, ctx, post.ID, "?sync=true&resend=true")
			f.processor.Stop() // waits for the run
			want := 1
			if refuse {
				want = 0
			}
			if got := f.resends(t); len(got) != want || f.sent != 1 || f.read(t, post.ID).Status != domain.PostStatusPublished {
				t.Fatalf("%d entries, %d requests, stored %+v", len(got), f.sent, f.read(t, post.ID))
			}
		})
	}
}

// readOnlyStore refuses to store that a post is published; unreadable: from then on it does not answer at all.
type readOnlyStore struct {
	database.Store
	unreadable, gone bool
}

func (s *readOnlyStore) MarkPostPublished(context.Context, string, domain.Publication) (domain.PublishRecord, error) {
	s.gone = s.unreadable
	return domain.PublishRecord{}, errors.New("read-only transaction")
}

func (s *readOnlyStore) GetPostByID(ctx context.Context, id string) (*domain.Post, error) {
	if s.gone {
		return nil, errors.New("connection refused")
	}
	return s.Store.GetPostByID(ctx, id)
}

// silentStore stores that a post is published, but its answer is always lost.
type silentStore struct{ database.Store }

func (s silentStore) MarkPostPublished(ctx context.Context, id string, pub domain.Publication) (domain.PublishRecord, error) {
	rec, err := s.Store.MarkPostPublished(ctx, id, pub)
	return rec, errors.Join(err, domain.ErrMaybeStored)
}

// startedMeanwhile lets another process start every queued post first.
type startedMeanwhile struct{ database.Store }

func (s startedMeanwhile) StartPost(ctx context.Context, id, queued, run string) (*domain.Post, error) {
	if _, err := s.Store.StartPost(ctx, id, queued, "another process"); err != nil {
		return nil, err
	}
	return s.Store.StartPost(ctx, id, queued, run)
}

// Without the queue the post stays QUEUED in the same run, so that a later click or recovery sends it once.
func TestPublishNowWithoutAQueue(t *testing.T) {
	for _, query := range []string{"", "?sync=true"} {
		t.Run("publish-now"+query, func(t *testing.T) {
			f := newPublishFixture(t, graphOK, func(l *worker.Limits) { l.DirectRuns = 0 })
			post, queue := f.post(t, domain.PostStatusScheduled), f.redis
			f.redis = redis.NewClient("invalid-address", "", 0)
			var run string
			for click := range 2 {
				rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now"+query, "", "")
				var got publishAnswer
				decode(t, rec, &got)
				if rec.Code != 503 || got.Error != "queue unavailable; the post stays queued and will be published when the queue is back" {
					t.Fatalf("click %d: %d %s", click, rec.Code, rec.Body.String())
				}
				stored := f.read(t, post.ID)
				if stored.Status != domain.PostStatusQueued || stored.PublishRun == "" || (run != "" && stored.PublishRun != run) {
					t.Fatalf("click %d stored %+v", click, stored)
				}
				run = stored.PublishRun
			}
			f.redis = queue
			rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now"+query, "", "")
			job, err := queue.DequeuePublishJob(f.ctx, domain.QueueTierFast, 0)
			if rec.Code != 202 || err != nil || job == nil || !job.Fits(f.read(t, post.ID)) || f.read(t, post.ID).PublishRun != run {
				t.Fatalf("%d %s, job %+v %v", rec.Code, rec.Body.String(), job, err)
			}
		})
	}
}

// The API stops while a request waits for the result: the run is cut and stored, and a later request goes to the queue.
func TestPublishNowWhileTheAPIStops(t *testing.T) {
	sending := make(chan struct{})
	f := newPublishFixture(t, func(r *http.Request) (*http.Response, error) {
		close(sending)
		<-r.Context().Done()
		return nil, r.Context().Err()
	}, func(l *worker.Limits) { l.Stop = 20 * time.Millisecond })
	post, later := f.post(t, domain.PostStatusScheduled), f.post(t, domain.PostStatusScheduled)
	answer := make(chan *httptest.ResponseRecorder)
	go func() {
		answer <- doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
	}()
	<-sending
	f.processor.Stop()
	rec := <-answer
	var got publishAnswer
	decode(t, rec, &got)
	if rec.Code != 502 || got.Post.Status != domain.PostStatusFailed || !got.Post.Unconfirmed {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+later.ID+"/publish-now?sync=true", "", ""); rec.Code != 202 || f.read(t, later.ID).Status != domain.PostStatusQueued {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if job, err := f.redis.DequeuePublishJob(f.ctx, domain.QueueTierFast, 0); err != nil || !job.Fits(f.read(t, later.ID)) || f.sent != 1 {
		t.Fatalf("job %+v %v, %d requests", job, err, f.sent)
	}
}

// What an AI agent is told when the run goes on, and when the platform refuses the post.
func TestMCPPublishNowAnswers(t *testing.T) {
	answer := make(chan struct{})
	f := newPublishFixture(t, func(*http.Request) (*http.Response, error) {
		<-answer
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":100,"message":"no"}}`))}, nil
	}, func(l *worker.Limits) { l.DirectWait = 20 * time.Millisecond })
	approver := memberWithRoles(t, f.Server, f.store, "approver@mcp.test", map[string]domain.GroupRole{f.channel.ID: domain.GroupRoleApprover})
	publish := func() string {
		return f.tool(t, approver, "publish_now", map[string]any{"id": f.post(t, domain.PostStatusScheduled).ID, "confirm": true, "sync": true})
	}
	if out := publish(); strings.Contains(out, `"isError":true`) || !strings.Contains(out, "Post is still being published") {
		t.Errorf("still running: %s", out)
	}
	close(answer)
	f.processor.Stop()

	f = newPublishFixture(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":100,"message":"no"}}`))}, nil
	}, nil)
	approver = memberWithRoles(t, f.Server, f.store, "approver@mcp.test", map[string]domain.GroupRole{f.channel.ID: domain.GroupRoleApprover})
	if out := publish(); !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "HTTP 502") {
		t.Errorf("refused: %s", out)
	}
}

// "Publish now" makes a post due now, so recovery measures its lateness from the click. A broker failure keeps it QUEUED.
func TestPublishNowQueuesThePost(t *testing.T) {
	f := newPublishFixture(t, graphOK, nil)
	post := f.post(t, domain.PostStatusScheduled)
	if rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now", "", ""); rec.Code != 202 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	queued := f.read(t, post.ID)
	if queued.Status != domain.PostStatusQueued || queued.PublishRun == "" || time.Since(queued.ScheduledAt).Abs() > time.Minute {
		t.Fatalf("stored %+v", queued)
	}
	if rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now", "", ""); rec.Code != 202 || f.read(t, post.ID).PublishRun != queued.PublishRun {
		t.Fatalf("a second click made another run: %d", rec.Code)
	}
}

// T13: an editor has no way to send an unconfirmed post again; an approver has one, and it asks.
func TestUnconfirmedPostIsNotSentAgain(t *testing.T) {
	f := newPublishFixture(t, graphOK, nil)
	editor := memberWithRoles(t, f.Server, f.store, "editor@unconfirmed.test", map[string]domain.GroupRole{f.channel.ID: domain.GroupRoleEditor})
	approver := memberWithRoles(t, f.Server, f.store, "approver@unconfirmed.test", map[string]domain.GroupRole{f.channel.ID: domain.GroupRoleApprover})
	call := func(token, method, path, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/posts/"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Organization-ID", domain.DefaultOrganizationID)
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	tool := func(token, name string, args map[string]any) string { t.Helper(); return f.tool(t, token, name, args) }
	post := f.unconfirmed(t)
	tomorrow := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	untouched := func(what string) {
		t.Helper()
		if got := f.read(t, post.ID); got.Status != domain.PostStatusFailed || !got.OutcomeUnknown || got.PublishRun != post.PublishRun || got.NextRetryAt != nil || f.sent != 0 {
			t.Fatalf("%s changed the post: %+v", what, got)
		}
	}
	for _, token := range []string{editor, approver} {
		for _, tc := range []struct{ method, path, body string }{
			{"PATCH", "", `{"content":"new"}`},
			{"PATCH", "", `{"scheduled_at":"` + tomorrow + `"}`},
			{"POST", "/unschedule", ""},
			{"POST", "/publish-now", ""},
			{"POST", "/publish-now?sync=true", ""},
		} {
			code, body := call(token, tc.method, post.ID+tc.path, tc.body)
			if want := 409; code != want && !(token == editor && strings.HasPrefix(tc.path, "/publish-now") && code == 403) {
				t.Errorf("%s %s: %d %s", tc.method, tc.path, code, body)
			}
			untouched(tc.method + tc.path)
		}
		if code, body := call(token, "POST", post.ID+"/submit-approval", `{"content":"new"}`); code != 400 {
			t.Errorf("submit-approval: %d %s", code, body)
		}
		untouched("submit-approval")
		for name, args := range map[string]map[string]any{
			"update_post":     {"id": post.ID, "scheduled_at": tomorrow},
			"unschedule_post": {"id": post.ID},
			"publish_now":     {"id": post.ID, "confirm": true, "sync": true},
		} {
			if out := tool(token, name, args); !strings.Contains(out, `"isError":true`) || !(strings.Contains(out, "HTTP 409") || strings.Contains(out, "HTTP 403")) {
				t.Errorf("MCP %s: %s", name, out)
			}
			untouched("MCP " + name)
		}
	}
	if code, body := call(editor, "POST", post.ID+"/publish-now?sync=true&resend=true", ""); code != 403 {
		t.Fatalf("an editor sent it again: %d %s", code, body)
	}
	untouched("resend by an editor")

	if out := tool(approver, "get_post", map[string]any{"id": post.ID}); !strings.Contains(out, `publication_unconfirmed\":true`) || strings.Contains(out, post.PublishRun) {
		t.Fatalf("what a client sees: %s", out)
	}
	if got := f.resends(t); len(got) != 0 {
		t.Fatalf("nothing was sent again, but the history says so: %+v", got)
	}
	if out := tool(approver, "publish_now", map[string]any{"id": post.ID, "confirm": true, "sync": true, "resend": true}); strings.Contains(out, `"isError":true`) || f.sent != 1 {
		t.Fatalf("the approver's resend: %s", out)
	}
	if user, err := f.store.GetUserByEmail(f.ctx, "approver@unconfirmed.test"); err != nil || len(f.resends(t)) != 1 || *f.resends(t)[0].UserID != user.ID {
		t.Fatalf("the history does not name the approver: %+v %v", f.resends(t), err)
	}
	if got := f.read(t, post.ID); got.Status != domain.PostStatusPublished || got.Unconfirmed() {
		t.Fatalf("stored %+v", got)
	}

	cancelled := f.unconfirmed(t)
	if code, body := call(editor, "POST", cancelled.ID+"/cancel", ""); code != 200 {
		t.Fatalf("cancel: %d %s", code, body)
	}
	logs, err := f.store.ListAuditLogs(f.ctx, domain.DefaultOrganizationID, 1)
	if err != nil || len(logs) != 1 || logs[0].Action != "POST_CANCEL" || logs[0].EntityID != cancelled.ID ||
		string(logs[0].Details) != `{"previous_status":"FAILED","publication_unconfirmed":true}` {
		t.Fatalf("audit %+v %v", logs, err)
	}
}
