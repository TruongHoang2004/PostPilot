package database_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/worker"
)

// Several PostPilot processes over one store, one queue and one scripted platform. Any call of a process to them can be
// made to fail or to be the last thing the process ever does.

type faultKind int

const (
	noFault       faultKind = iota
	dieBefore               // the process is gone before the call
	dieAfter                // the call takes effect, the process never sees the answer
	failUnwritten           // the call fails without an effect
	writeThenFail           // the call takes effect and reports an error
	writeTwice              // the effect happens twice, as when database/sql repeats a statement
	writeThenDown           // as writeThenFail, and from then on the database does not answer this process
)

var faultNames = map[faultKind]string{noFault: "no fault", dieBefore: "die before", dieAfter: "die after", failUnwritten: "fail without writing", writeThenFail: "write, then fail", writeTwice: "write twice"}

type fault struct {
	kind faultKind
	at   int    // the n-th call, from 0
	name string // instead of at: every call with this name
}

var (
	errInjected = errors.New("injected failure")
	errLost     = fmt.Errorf("%w: %w", domain.ErrMaybeStored, errInjected) // of a write that has taken effect
)

// faults decides the fate of every call of one process.
type faults struct {
	mu    sync.Mutex
	calls []string
	fault fault
	dead  chan struct{} // closed when the process is gone
	over  chan struct{} // closed when the test ends
	gone  bool
	down  bool              // the database does not answer
	first map[string]func() // runs once, right before the first call with this name
}

func (f *faults) next(name string) faultKind {
	f.mu.Lock()
	n := len(f.calls)
	f.calls = append(f.calls, name)
	gone, kind := f.gone, noFault
	if f.fault.name == name || (f.fault.name == "" && f.fault.at == n) {
		kind = f.fault.kind
	}
	if f.down && !slices.Contains([]string{"Publish", "Begin", "Finish", "Ask", "Comment", "Telegram"}, name) {
		kind = failUnwritten
	}
	f.down = f.down || kind == writeThenDown
	before := f.first[name]
	delete(f.first, name)
	f.mu.Unlock()
	if gone || kind == dieBefore {
		f.die()
	}
	if before != nil {
		before()
	}
	return kind
}

// die ends every goroutine of the process at its next call: it waits until the test is over and exits.
func (f *faults) die() {
	f.kill()
	<-f.over
	runtime.Goexit()
}

// kill ends the process from outside, whatever it is doing: nothing it still does has an effect.
func (f *faults) kill() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.gone {
		f.gone = true
		close(f.dead)
	}
}

// stopIfDead ends a goroutine whose process has died in another one.
func (f *faults) stopIfDead() {
	f.mu.Lock()
	gone := f.gone
	f.mu.Unlock()
	if gone {
		f.die()
	}
}

func (f *faults) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func through[T any](f *faults, name string, call func() (T, error)) (T, error) {
	var none T
	switch f.next(name) {
	case dieAfter:
		_, _ = call()
		f.die()
	case failUnwritten:
		return none, errInjected
	case writeThenFail, writeThenDown:
		got, err := call()
		if err != nil {
			return got, err
		}
		switch any(got).(type) {
		case domain.PublishRecord, []domain.RecoveredPost: // the stores report these together with a lost commit
			return got, errLost
		}
		return none, errLost
	case writeTwice:
		_, _ = call()
	}
	return call()
}

func throughErr(f *faults, name string, call func() error) error {
	_, err := through(f, name, func() (struct{}, error) { return struct{}{}, call() })
	return err
}

// faultyStore names every method a publishing process uses. The embedded interface is nil on purpose: a call that is not
// listed here panics instead of slipping past the faults.
type faultyStore struct {
	database.Store
	f    *faults
	real database.Store
	orgs []string // the only workspaces this process serves
}

func (s *faultyStore) ListOrganizationsForWorker(ctx context.Context) ([]domain.Organization, error) {
	return through(s.f, "ListOrganizationsForWorker", func() ([]domain.Organization, error) {
		orgs := make([]domain.Organization, len(s.orgs))
		for i, id := range s.orgs {
			orgs[i].ID = id
		}
		return orgs, ctx.Err()
	})
}
func (s *faultyStore) GetPostByID(ctx context.Context, id string) (*domain.Post, error) {
	return through(s.f, "GetPostByID", func() (*domain.Post, error) { return s.real.GetPostByID(ctx, id) })
}
func (s *faultyStore) GetChannelByID(ctx context.Context, id string) (*domain.Channel, error) {
	return through(s.f, "GetChannelByID", func() (*domain.Channel, error) { return s.real.GetChannelByID(ctx, id) })
}
func (s *faultyStore) ClaimDuePosts(ctx context.Context, now time.Time, n int) ([]domain.Post, error) {
	return through(s.f, "ClaimDuePosts", func() ([]domain.Post, error) { return s.real.ClaimDuePosts(ctx, now, n) })
}
func (s *faultyStore) QueuePost(ctx context.Context, id, from string, at time.Time) (*domain.Post, error) {
	return through(s.f, "QueuePost", func() (*domain.Post, error) { return s.real.QueuePost(ctx, id, from, at) })
}
func (s *faultyStore) StartPost(ctx context.Context, id, queued, run string) (*domain.Post, error) {
	return through(s.f, "StartPost", func() (*domain.Post, error) { return s.real.StartPost(ctx, id, queued, run) })
}
func (s *faultyStore) RenewRun(ctx context.Context, id, run string) error {
	return throughErr(s.f, "RenewRun", func() error { return s.real.RenewRun(ctx, id, run) })
}
func (s *faultyStore) SavePublishHandle(ctx context.Context, id, run, sealed string) error {
	return throughErr(s.f, "SavePublishHandle", func() error { return s.real.SavePublishHandle(ctx, id, run, sealed) })
}
func (s *faultyStore) DropPublishHandle(ctx context.Context, id, run string) error {
	return throughErr(s.f, "DropPublishHandle", func() error { return s.real.DropPublishHandle(ctx, id, run) })
}
func (s *faultyStore) MarkPostAwaiting(ctx context.Context, id, run string, first time.Duration) error {
	return throughErr(s.f, "MarkPostAwaiting", func() error { return s.real.MarkPostAwaiting(ctx, id, run, first) })
}
func (s *faultyStore) ClaimPoll(ctx context.Context, lease time.Duration) (*domain.AwaitingPost, error) {
	return through(s.f, "ClaimPoll", func() (*domain.AwaitingPost, error) { return s.real.ClaimPoll(ctx, lease) })
}
func (s *faultyStore) PlanPoll(ctx context.Context, id, run string, after time.Duration) error {
	return throughErr(s.f, "PlanPoll", func() error { return s.real.PlanPoll(ctx, id, run, after) })
}
func (s *faultyStore) MarkPostHandedOver(ctx context.Context, id, run string) error {
	return throughErr(s.f, "MarkPostHandedOver", func() error { return s.real.MarkPostHandedOver(ctx, id, run) })
}
func (s *faultyStore) MarkPostPublished(ctx context.Context, id string, pub domain.Publication) (domain.PublishRecord, error) {
	return through(s.f, "MarkPostPublished", func() (domain.PublishRecord, error) { return s.real.MarkPostPublished(ctx, id, pub) })
}
func (s *faultyStore) MarkPostFailedOrRetry(ctx context.Context, id, run string, end domain.RunFailure) error {
	return throughErr(s.f, "MarkPostFailedOrRetry", func() error { return s.real.MarkPostFailedOrRetry(ctx, id, run, end) })
}
func (s *faultyStore) FindMediaAssets(ctx context.Context, urls []string) ([]domain.MediaAsset, error) {
	return through(s.f, "FindMediaAssets", func() ([]domain.MediaAsset, error) { return s.real.FindMediaAssets(ctx, urls) })
}
func (s *faultyStore) RecoverRuns(ctx context.Context, a domain.RecoveryAges) ([]domain.RecoveredPost, error) {
	return through(s.f, "RecoverRuns", func() ([]domain.RecoveredPost, error) { return s.real.RecoverRuns(ctx, a) })
}
func (s *faultyStore) ListPostComments(ctx context.Context, id string) ([]domain.PostComment, error) {
	return through(s.f, "ListPostComments", func() ([]domain.PostComment, error) { return s.real.ListPostComments(ctx, id) })
}
func (s *faultyStore) SetPostCommentResult(ctx context.Context, id, status, ext, msg string) error {
	return throughErr(s.f, "SetPostCommentResult", func() error { return s.real.SetPostCommentResult(ctx, id, status, ext, msg) })
}
func (s *faultyStore) UpdateChannelRateLimit(ctx context.Context, id string, usage domain.RateLimitUsage) error {
	return throughErr(s.f, "UpdateChannelRateLimit", func() error { return s.real.UpdateChannelRateLimit(ctx, id, usage) })
}
func (s *faultyStore) InsertPublishLog(ctx context.Context, l *domain.PublishLog) error {
	return throughErr(s.f, "InsertPublishLog", func() error { entry := *l; return s.real.InsertPublishLog(ctx, &entry) })
}
func (s *faultyStore) UpdateChannelTokenStatus(ctx context.Context, id, status string, at time.Time) error {
	return throughErr(s.f, "UpdateChannelTokenStatus", func() error { return s.real.UpdateChannelTokenStatus(ctx, id, status, at) })
}

// site is the platform and the operators' chat: what the outside world has seen.
type site struct {
	mu       sync.Mutex
	kind     string         // how it publishes: plain, session or announced
	starts   int            // publications that were requested
	public   []string       // ids of the posts that are public
	open     map[string]int // publish_id -> questions asked; -1: the session has not been finished
	stuck    string         // publish_id of a publication that is never confirmed
	comments map[string]int // how often each comment was posted
	notices  []string       // first line of each operator message
	texts    []string       // whole messages
	requests []domain.PublishRequest
	publish  publishScript // nil: as its kind does
	desc     domain.PlatformDescriptor
}

const (
	plain     = "plain"     // like Facebook: one request, whose answer is the id
	session   = "session"   // like a resumable upload: the handle comes before anything can be public
	announced = "announced" // like TikTok: the start is the publication, and its answer names it
)

var siteKinds = []string{plain, session, announced}

// publishScript answers Publish instead of the site. accept makes the post public and returns its id.
type publishScript func(ctx context.Context, req domain.PublishRequest, accept func() string) (*domain.PublishResult, error)

func (s *site) count(what func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	what()
}

func (s *site) acceptLocked() string {
	id := fmt.Sprintf("ext-%d", len(s.public)+1)
	s.public = append(s.public, id)
	return id
}

// adapter is one process's connection to the site.
type adapter struct {
	f    *faults
	site *site
}

func (a *adapter) Platform() domain.PlatformType       { return a.site.desc.Platform }
func (a *adapter) Describe() domain.PlatformDescriptor { return a.site.desc }
func (a *adapter) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return nil, errors.New("not used")
}

func (a *adapter) Publish(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	a.site.count(func() {
		a.site.requests = append(a.site.requests, req)
		if len(req.Handle) == 0 {
			a.site.starts++
		}
	})
	if a.site.publish != nil {
		return a.site.publish(ctx, req, func() (id string) {
			a.site.count(func() { id = a.site.acceptLocked() })
			return id
		})
	}
	result := &domain.PublishResult{}
	request := func(action string, effect func()) error {
		_, err := through(a.f, action, func() (struct{}, error) { a.site.count(effect); return struct{}{}, nil })
		step := domain.PublishStepOutcome{Action: action, HTTPStatus: 200, Error: err}
		if err != nil {
			step.HTTPStatus = 0
		}
		result.Steps = append(result.Steps, step)
		return err
	}
	if a.site.kind == plain {
		var id string
		if err := request("Publish", func() { id = a.site.acceptLocked() }); err != nil {
			return result, err
		}
		result.ExternalPostID = id
		return result, nil
	}
	id := req.Handle["publish_id"]
	if id == "" {
		begin := func() {
			id = fmt.Sprintf("secret-publication-%d", len(a.site.open)+1)
			a.site.open[id] = -1
			if a.site.kind == announced {
				a.site.open[id] = 0
				a.site.acceptLocked()
			}
		}
		if err := request("Begin", begin); err != nil {
			if a.site.kind == session {
				err = domain.NothingPublic(err)
			}
			return result, err
		}
		if err := req.SaveHandle(domain.PublishHandle{"publish_id": id}); err != nil {
			return result, err
		}
		if a.site.kind == announced {
			result.Pending = true
			return result, nil
		}
	}
	var asked int
	a.site.count(func() { asked = a.site.open[id] })
	if asked < 0 {
		if err := request("Finish", func() {
			if a.site.open[id] < 0 { // a repeated finish does not publish again
				a.site.open[id] = 0
				a.site.acceptLocked()
			}
		}); err != nil {
			return result, err
		}
		result.Pending = true
		return result, nil
	}
	if err := request("Ask", func() { a.site.open[id]++; asked = a.site.open[id] }); err != nil {
		return result, err
	}
	if asked < 2 || id == a.site.stuck {
		result.Pending = true
		return result, nil
	}
	result.ExternalPostID = a.site.public[len(a.site.public)-1]
	return result, nil
}

func (a *adapter) Comment(_ context.Context, req domain.CommentRequest) (*domain.CommentResult, error) {
	return through(a.f, "Comment", func() (*domain.CommentResult, error) {
		a.site.count(func() { a.site.comments[req.Message]++ })
		return &domain.CommentResult{CommentID: "c-" + req.Message, Step: domain.PublishStepOutcome{Action: "COMMENT", HTTPStatus: 200}}, nil
	})
}

// process is one worker or API process.
type process struct {
	*faults
	*worker.Processor
	store *faultyStore
	sched *worker.Scheduler
}

// world is one workspace with a post, seen by any number of processes.
type world struct {
	*credEnv
	site  *site
	real  domain.PublisherPort // the platform, instead of the site
	files domain.MediaSource
	queue *redis.Client
	page  *domain.Channel
	over  chan struct{}
	every time.Duration // between two due scans and two rounds of polling of a started process
	quiet bool          // there is no Telegram
	// cleaner, when set, is the media cleaner of every process.
	cleaner worker.MediaCleaner
}

var quickLimits = worker.Limits{
	Renew: time.Hour, GiveUp: 2 * time.Hour, Ages: ages, RecoverEvery: time.Hour, RecoverFirst: time.Hour,
	PollPlaces: 8, PollPosts: 10, PollTurn: time.Minute, PollLease: 3 * time.Minute, PollCall: 5 * time.Second, LookAgain: 200 * time.Millisecond, PollFor: 24 * time.Hour,
	PollPause: time.Hour, HoldMin: time.Minute, HoldMax: 24 * time.Hour, WaitStep: time.Hour, TellWait: time.Hour,
	Outcome: time.Second, Stop: 5 * time.Second, DirectRuns: 4, DirectWait: 5 * time.Second,
	CommentDelays: []time.Duration{0, time.Millisecond},
}

// onBothWorlds runs a test in a workspace of its own on each store. Its subtests may call t.Parallel.
func onBothWorlds(t *testing.T, test func(t *testing.T, newWorld func(t *testing.T) *world)) {
	t.Helper()
	t.Run("memory", func(t *testing.T) {
		test(t, func(t *testing.T) *world { return newWorld(t, nil, database.NewInMemoryStore()) })
	})
	t.Run("postgres", func(t *testing.T) {
		if os.Getenv("POSTPILOT_TEST_DATABASE_URL") == "" {
			t.Skip("disposable PostgreSQL not configured; set POSTPILOT_TEST_DATABASE_URL")
		}
		db := openPostgres(t)
		db.SetMaxOpenConns(20)
		if _, err := database.NewMigrator(db, slog.New(slog.DiscardHandler)).Up(t.Context()); err != nil {
			t.Fatal(err)
		}
		store := database.NewPostgresStore(db)
		test(t, func(t *testing.T) *world { return newWorld(t, db, store) })
	})
}

func newWorld(t *testing.T, db *sql.DB, store database.Store) *world {
	t.Helper()
	w := &world{credEnv: newCredEnv(t, db, func() database.Store { return store }), queue: redis.NewInMemoryClient(), over: make(chan struct{}), every: time.Hour,
		site: &site{kind: plain, open: map[string]int{}, comments: map[string]int{}, desc: domain.PlatformDescriptor{Platform: rotating, DisplayName: "Rotating", AccountNoun: "Account", MediaTypes: []string{domain.MediaTypeNone}, Comments: true}}}
	t.Cleanup(func() { close(w.over) })
	sealed, err := w.cipher.Encrypt("token")
	if err != nil {
		t.Fatal(err)
	}
	if w.page, err = store.UpsertChannel(w.ctx, &domain.Channel{Platform: rotating, ExternalID: unique("page"), Name: "Shop A", EncryptedAccessToken: sealed, TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *world) process(f fault, change ...func(*worker.Limits)) *process {
	w.t.Helper()
	p := &process{faults: &faults{fault: f, dead: make(chan struct{}), over: w.over}}
	p.store = &faultyStore{f: p.faults, real: w.store, orgs: []string{w.org}}
	platform := domain.PublisherPort(&adapter{p.faults, w.site})
	if w.real != nil {
		platform = w.real
	}
	registry, err := domain.NewPublisherRegistry(platform)
	if err != nil {
		w.t.Fatal(err)
	}
	chat := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var body struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, err := through(p.faults, "Telegram", func() (int, error) {
			w.site.count(func() {
				first, _, _ := strings.Cut(body.Text, " ·")
				w.site.notices, w.site.texts = append(w.site.notices, first), append(w.site.texts, body.Text)
			})
			return 0, nil
		}); err != nil {
			rw.WriteHeader(http.StatusBadGateway)
		}
		_, _ = rw.Write([]byte(`{"ok":true}`))
	}))
	w.t.Cleanup(func() { // not Close: it waits for the calls of a dead process
		_ = chat.Listener.Close()
		chat.CloseClientConnections()
	})
	logger := slog.New(slog.NewTextHandler(w.logs, nil))
	bot := "1:t"
	if w.quiet {
		bot = ""
	}
	notif := notifier.NewTelegramNotifier(bot, "-100", logger).WithAPIBase(chat.URL)
	cfg := &config.Config{RateLimitThresholdPercent: 80, FastWorkerConcurrency: 1, HeavyWorkerConcurrency: 1, UploadWorkerConcurrency: 1, SchedulerInterval: w.every, TokenCheckInterval: time.Hour, HealthCheckInterval: time.Hour}
	limits := quickLimits
	for _, c := range change {
		c(&limits)
	}
	creds := w.service(w.store)
	p.Processor = worker.NewProcessor(cfg, p.store, w.queue, creds, registry, notif, logger).WithLimits(limits)
	if w.files != nil {
		p.WithMedia(w.files)
	}
	if w.cleaner != nil {
		p.WithMediaCleaner(w.cleaner)
	}
	p.sched = worker.NewScheduler(cfg, p.store, w.queue, creds, registry, notif, logger)
	return p
}

// do runs work of a process and returns when it has ended or the process has died.
func (p *process) do(t *testing.T, work func()) {
	t.Helper()
	ended := make(chan struct{})
	go func() { work(); close(ended) }()
	select {
	case <-ended:
	case <-p.dead:
	case <-time.After(20 * time.Second):
		t.Fatalf("the process hangs after %q", p.log())
	}
}

// tick is one round of a worker: recovery, due posts, every job that is in the queue, and the waiting posts.
func (w *world) tick(p *process) {
	_ = p.RecoverAll(w.ctx)
	p.sched.ScanAndEnqueueDuePosts(w.ctx)
	w.drain(p)
	w.poll(p)
}

// poll lets a process ask about every waiting post that is due.
func (w *world) poll(p *process) {
	for p.Poll(w.ctx, func() {}) {
	}
}

var tiers = []string{domain.QueueTierFast, domain.QueueTierHeavy, domain.QueueTierUpload}

func (w *world) drain(p *process) {
	for w.jobs() > 0 {
		for _, tier := range tiers {
			if w.depth(tier) == 0 {
				continue
			}
			job, err := w.queue.DequeuePublishJob(w.ctx, tier, 0)
			if err != nil {
				return
			}
			_ = p.ProcessJob(w.ctx, *job)
		}
	}
}

func (w *world) depth(tier string) int {
	n, _ := w.queue.QueueDepth(w.t.Context(), tier)
	return n
}

func (w *world) jobs() (n int) {
	for _, tier := range tiers {
		n += w.depth(tier)
	}
	return n
}

// settle lets healthy workers run until the post rests, with enough time between the rounds for every retry and recovery.
func (w *world) settle(id string) *domain.Post {
	w.t.Helper()
	b := w.process(fault{at: -1})
	for range 12 {
		w.age(16 * time.Minute)
		b.do(w.t, func() { w.tick(b) })
		post := w.read(id)
		if post.Status == domain.PostStatusPublished || post.Status == domain.PostStatusCancelled || (post.Status == domain.PostStatusFailed && post.NextRetryAt == nil) {
			return post
		}
	}
	w.t.Fatalf("the post never rests: %s", w.state(id))
	return nil
}
