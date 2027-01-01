package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/app/credentials"
	"github.com/TruongHoang2004/PostPilot/internal/config"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// Processor publishes queued posts. The worker process runs its loops over the `FAST`, `HEAVY` and `UPLOAD` queues and
// its recovery; the API process uses it for requests that wait for the result.
type Processor struct {
	cfg      *config.Config
	store    database.Store
	redis    *redis.Client
	creds    *credentials.Service
	registry *domain.PublisherRegistry
	notifier *notifier.TelegramNotifier
	logger   *slog.Logger
	limits   Limits
	media    domain.MediaSource // nil: no storage

	direct chan struct{} // one entry per run of PublishDirect
	polls  polls

	mu       sync.Mutex
	stopping bool
	active   sync.WaitGroup  // loops, direct runs and alerts of recovery
	telling  sync.Mutex      // held while recovery sends the alerts of a workspace
	cut      context.Context // ends when running runs have to stop
	cutAll   context.CancelFunc
	cleaner  MediaCleaner // nil: media cleanup disabled (MEDIA_CLEANUP_ENABLED=false)
}

// MediaCleaner deletes a published post's media in the background (implemented by mediacleanup.Cleaner).
type MediaCleaner interface {
	Schedule(ctx context.Context, postID string, picture func(context.Context) (string, error))
}

func NewProcessor(
	cfg *config.Config,
	store database.Store,
	redisClient *redis.Client,
	creds *credentials.Service,
	registry *domain.PublisherRegistry,
	notif *notifier.TelegramNotifier,
	logger *slog.Logger,
) *Processor {
	if registry == nil {
		panic("worker.NewProcessor: nil publisher registry")
	}
	p := &Processor{
		cfg:      cfg,
		store:    store,
		redis:    redisClient,
		creds:    creds,
		registry: registry,
		notifier: notif,
		logger:   logger,
		polls:    polls{known: map[string]bool{}},
	}
	p.cut, p.cutAll = context.WithCancel(context.Background())
	return p.WithLimits(DefaultLimits)
}

// WithLimits replaces the limits. Call it before the processor is used.
func (p *Processor) WithLimits(l Limits) *Processor {
	p.limits = l
	p.direct = make(chan struct{}, l.DirectRuns)
	return p
}

// WithMedia sets where the files of the posts are read from. Call it before the processor is used.
func (p *Processor) WithMedia(source domain.MediaSource) *Processor {
	p.media = source
	return p
}

// WithMediaCleaner enables media cleanup after publishing; nil keeps it disabled.
func (p *Processor) WithMediaCleaner(c MediaCleaner) *Processor {
	p.cleaner = c
	return p
}

// scheduleMediaCleanup starts the post's media cleanup when it is enabled. It runs after the comments,
// so their images are posted (or FAILED, which keeps them) before anything is deleted.
func (p *Processor) scheduleMediaCleanup(ctx context.Context, post *domain.Post, externalPostID string) {
	if p.cleaner == nil {
		return
	}
	p.cleaner.Schedule(ctx, post.ID, p.pictureSource(post.ChannelID, externalPostID, post.MediaType))
}

// pictureSource looks up the platform's preview image of the published object when the cleaner asks
// for it; the token is fetched only then, never kept for the retries.
func (p *Processor) pictureSource(channelID, externalPostID, mediaType string) func(context.Context) (string, error) {
	return PictureSource(p.store, p.registry, p.creds, channelID, externalPostID, mediaType)
}

// Start launches the loops over the queues, the recovery of abandoned posts and the polling of waiting ones. They end with
// ctx; the runs they have started do not, see Stop.
func (p *Processor) Start(ctx context.Context) {
	launch := func(loop func()) {
		if !p.begin() {
			return
		}
		go func() {
			defer p.active.Done()
			loop()
		}()
	}
	for i := 1; i <= p.cfg.FastWorkerConcurrency; i++ {
		launch(func() { p.workerLoop(ctx, fmt.Sprintf("fast-worker-%d", i), domain.QueueTierFast) })
	}
	for i := 1; i <= p.cfg.HeavyWorkerConcurrency; i++ {
		launch(func() { p.workerLoop(ctx, fmt.Sprintf("heavy-worker-%d", i), domain.QueueTierHeavy) })
	}
	if slices.ContainsFunc(p.registry.Platforms(), func(d domain.PlatformDescriptor) bool { return d.SendsFiles }) {
		for i := 1; i <= p.cfg.UploadWorkerConcurrency; i++ {
			launch(func() { p.workerLoop(ctx, fmt.Sprintf("upload-worker-%d", i), domain.QueueTierUpload) })
		}
	}
	launch(func() { p.recoveryLoop(ctx) })
	launch(func() { p.pollLoop(ctx) })
}

// begin registers work that Stop waits for. It reports false once Stop was called.
func (p *Processor) begin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopping {
		return false
	}
	p.active.Add(1)
	return true
}

// Stop lets running runs finish for Limits.Stop, then cuts them and gives them Limits.Outcome to store how they ended.
// The context of Start must have ended before.
func (p *Processor) Stop() {
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
	idle := make(chan struct{})
	go func() {
		p.active.Wait()
		close(idle)
	}()
	select {
	case <-idle:
		return
	case <-time.After(p.limits.Stop):
	}
	p.logger.Warn("Cutting the runs that are still active")
	p.cutAll()
	select {
	case <-idle:
	case <-time.After(p.limits.Outcome):
		p.logger.Error("Stopped before every outcome was stored; recovery will end those posts")
	}
}

// runContext carries the workspace of the caller but ends only when Stop cuts the runs.
type runContext struct {
	context.Context // Processor.cut
	caller          context.Context
}

func (c runContext) Value(key any) any {
	if v := c.Context.Value(key); v != nil {
		return v
	}
	return c.caller.Value(key)
}

// detach returns the context of a run started by ctx.
func (p *Processor) detach(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(runContext{p.cut, ctx})
}

func (p *Processor) workerLoop(ctx context.Context, workerName string, tier string) {
	p.logger.Info("Worker started", "worker", workerName, "tier", tier)
	for {
		select {
		case <-ctx.Done():
			p.logger.Info("Worker stopping", "worker", workerName)
			return
		default:
		}

		// A job that is answered after ctx has ended is still taken: it is gone from the queue.
		job, err := p.redis.DequeuePublishJob(ctx, tier, 2)
		if err != nil {
			if errors.Is(err, redis.ErrQueueEmpty) || errors.Is(err, context.Canceled) {
				continue
			}
			p.logger.Warn("Queue dequeue error", "worker", workerName, "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			continue
		}

		p.logger.Info("Worker picked up job", "worker", workerName, "post_id", job.PostID, "attempt", job.Attempt)
		if job.OrganizationID == "" {
			p.logger.Error("Legacy job missing organization; operator reconciliation required", "post_id", job.PostID)
			continue
		}
		jobCtx := domain.WithTenantContext(ctx, &domain.TenantContext{OrganizationID: job.OrganizationID})
		if err := p.ProcessJob(jobCtx, *job); err != nil {
			p.logger.Warn("Job execution ended with error", "worker", workerName, "post_id", job.PostID, "error", err)
		}
	}
}

// ProcessJob publishes the post a job stands for. A job that does not fit the post any more (a duplicate, or the post
// was changed, cancelled or published meanwhile) is dropped without touching the post.
func (p *Processor) ProcessJob(ctx context.Context, job domain.PublishJobPayload) error {
	ctx, release := p.detach(ctx)
	defer release()
	post, err := p.store.GetPostByID(ctx, job.PostID)
	if err != nil {
		return fmt.Errorf("load post %s: %w", job.PostID, err)
	}
	switch {
	case !job.Fits(post):
		err = domain.ErrRunConflict
	case p.passesOn(post, job):
		return p.passOn(ctx, job)
	default:
		err = p.publish(ctx, post, job.Anew)
	}
	if errors.Is(err, domain.ErrRunConflict) {
		p.logger.Info("Dropped a job that does not fit its post any more", "post_id", job.PostID, "status", post.Status)
		return nil
	}
	return err
}

// passesOn reports whether the job belongs to the upload workers but has come to another one: the post, and with it whoever
// pushes its job, knows the kind of its media only.
func (p *Processor) passesOn(post *domain.Post, job domain.PublishJobPayload) bool {
	desc, ok := p.registry.Describe(post.Platform)
	return ok && desc.SendsFiles && job.QueueTier != domain.QueueTierUpload
}

// passOn gives a job to the upload workers. When it is lost on the way the post is still QUEUED, and recovery pushes its
// job again.
func (p *Processor) passOn(ctx context.Context, job domain.PublishJobPayload) error {
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	job.QueueTier = domain.QueueTierUpload
	if err := p.redis.EnqueuePublishJob(ctx, job); err != nil {
		return fmt.Errorf("pass post %s on to the upload workers: %w", job.PostID, err)
	}
	return nil
}

// postComments posts the post's pending comments in order. It is best effort: the post is already
// PUBLISHED, so a failure is recorded on that comment and never fails or re-publishes the post.
// A comment failing does not stop the following ones (each is judged on its own).
// It returns how many comments were posted and which ones failed.
func (p *Processor) postComments(ctx context.Context, post *domain.Post, channel domain.Channel, publisher domain.PublisherPort, token, externalPostID string, attempt int) (int, []commentFailure) {
	listing, cancel := p.outliving(ctx) // also after a stop: each comment then gets its failure stored
	defer cancel()
	comments, err := p.store.ListPostComments(listing, post.ID)
	if err != nil {
		p.logger.Error("cannot load post comments", "post_id", post.ID, "error", err)
		return 0, []commentFailure{{err: err}}
	}
	commenter, supported := publisher.(domain.CommenterPort)
	posted, failures := 0, []commentFailure{}
	for _, c := range comments {
		if c.Status == domain.CommentPosted {
			continue
		}
		err := fmt.Errorf("platform %s does not support comments", channel.Platform)
		if supported {
			err = p.postOneComment(ctx, post, channel, commenter, token, externalPostID, c, attempt, p.limits.CommentDelays)
		} else {
			p.recordComment(ctx, post.ID, c.ID, domain.CommentFailed, "", err.Error())
		}
		if err == nil {
			posted++
			continue
		}
		failures = append(failures, commentFailure{position: c.Position, err: err})
	}
	return posted, failures
}

var (
	// errCommentsHeld marks comments that were not sent because the post was changed while it was being published.
	errCommentsHeld = errors.New("not sent: the post was changed while it was being published")
	// errCommentsNoID marks comments that cannot be sent because the platform does not say where the post is.
	errCommentsNoID = errors.New("not sent: the platform gave no id for the post")
)

// refuseComments stores the pending comments of a post as failed without sending them. An approver can send them.
func (p *Processor) refuseComments(ctx context.Context, post *domain.Post, reason error) []commentFailure {
	ctx, cancel := p.outliving(ctx)
	defer cancel()
	comments, err := p.store.ListPostComments(ctx, post.ID)
	if err != nil {
		p.logger.Error("cannot load post comments", "post_id", post.ID, "error", err)
		return []commentFailure{{err: err}}
	}
	var failures []commentFailure
	for _, c := range comments {
		if c.Status == domain.CommentPending {
			p.recordComment(ctx, post.ID, c.ID, domain.CommentFailed, "", reason.Error())
			failures = append(failures, commentFailure{position: c.Position, err: reason})
		}
	}
	return failures
}

// ErrCommentsNotRetryable is returned by RetryFailedComments when the post is not published yet.
var ErrCommentsNotRetryable = errors.New("comments can only be retried on a published post")

// RetryFailedComments posts the FAILED comments of a published post again, one attempt each (a person
// is waiting on the result). It never touches the post itself. It returns how many comments it tried.
func (p *Processor) RetryFailedComments(ctx context.Context, postID string) (int, error) {
	post, err := p.store.GetPostByID(ctx, postID)
	if err != nil {
		return 0, fmt.Errorf("load post %s: %w", postID, err)
	}
	if post.Status != domain.PostStatusPublished || post.ExternalPostID == "" {
		return 0, ErrCommentsNotRetryable
	}
	comments, err := p.store.ListPostComments(ctx, post.ID)
	if err != nil {
		return 0, err
	}
	failed := make([]domain.PostComment, 0, len(comments))
	for _, c := range comments {
		if c.Status == domain.CommentFailed {
			failed = append(failed, c)
		}
	}
	if len(failed) == 0 {
		return 0, nil
	}
	channel, err := p.store.GetChannelByID(ctx, post.ChannelID)
	if err != nil {
		return 0, fmt.Errorf("load channel %s: %w", post.ChannelID, err)
	}
	if !channel.IsUsable() {
		return 0, fmt.Errorf("channel %s is inactive or its token status is %s; reconnect the Page first", channel.Name, channel.TokenStatus)
	}
	publisher, err := p.registry.Get(channel.Platform)
	if err != nil {
		return 0, err
	}
	commenter, ok := publisher.(domain.CommenterPort)
	if !ok {
		return 0, fmt.Errorf("platform %s does not support comments", channel.Platform)
	}
	token, err := p.creds.AccessToken(ctx, channel)
	var corrupt *credentials.CorruptError
	if errors.As(err, &corrupt) {
		return 0, errors.New("token decryption error")
	}
	if err != nil {
		return 0, err
	}
	tried, posted := 0, 0
	for _, c := range failed {
		claimed, err := p.store.ClaimFailedComment(ctx, c.ID)
		if err != nil {
			return tried, err
		}
		if !claimed {
			continue // posted or claimed by a concurrent retry meanwhile
		}
		tried++
		if p.postOneComment(ctx, post, *channel, commenter, token, post.ExternalPostID, c, post.RetryCount+1, []time.Duration{0}) == nil {
			posted++
		}
	}
	if posted > 0 {
		// A posted comment no longer holds its image, so the post's cleanup may go ahead now.
		p.scheduleMediaCleanup(ctx, post, post.ExternalPostID)
	}
	return tried, nil
}

func (p *Processor) recordComment(ctx context.Context, postID, commentID, status, externalID, msg string) {
	ctx, cancel := p.outliving(ctx) // a comment cut by a stop is stored as failed
	defer cancel()
	if err := p.store.SetPostCommentResult(ctx, commentID, status, externalID, msg); err != nil {
		p.logger.Error("comment outcome not saved", "post_id", postID, "comment_id", commentID, "status", status, "error", err)
	}
}

func (p *Processor) postOneComment(ctx context.Context, post *domain.Post, channel domain.Channel, commenter domain.CommenterPort, token, externalPostID string, c domain.PostComment, attempt int, delays []time.Duration) error {
	var lastErr error
attempts:
	for _, delay := range delays {
		select {
		case <-ctx.Done():
			lastErr = ctx.Err()
			break attempts
		case <-time.After(delay):
		}
		res, err := commenter.Comment(ctx, domain.CommentRequest{Channel: channel, AccessToken: token, ExternalObjectID: externalPostID, Message: c.Content, PhotoURL: commentPhotoURL(c)})
		var platErr domain.PublisherError
		isPlatErr := errors.As(err, &platErr)
		if res != nil {
			logEntry := &domain.PublishLog{
				PostID: post.ID, ChannelID: channel.ID, AttemptNumber: attempt, Action: res.Step.Action,
				HTTPStatus: res.Step.HTTPStatus, RequestSummary: res.Step.RequestSummary,
				ResponseBody: res.Step.RawResponse, DurationMs: res.Step.DurationMs,
			}
			if isPlatErr {
				logEntry.ErrorCode, logEntry.ErrorSubcode = platErr.ErrorCode(), platErr.Subcode()
			}
			logCtx, cancel := p.outliving(ctx)
			_ = p.store.InsertPublishLog(logCtx, logEntry)
			cancel()
		}
		if err == nil && res != nil && res.CommentID != "" {
			p.recordComment(ctx, post.ID, c.ID, domain.CommentPosted, res.CommentID, "")
			return nil
		}
		lastErr = err
		if isPlatErr && !platErr.IsRetryable() {
			break // permanent (e.g. missing pages_manage_engagement): retrying cannot help
		}
	}
	if lastErr == nil {
		lastErr = errors.New("comment failed")
	}
	p.recordComment(ctx, post.ID, c.ID, domain.CommentFailed, "", lastErr.Error())
	p.logger.Warn("comment failed; post stays published", "post_id", post.ID, "comment_id", c.ID, "error", lastErr)
	return lastErr
}

// commentPhotoURL is the public URL of the comment's image attachment (Facebook takes one per comment).
func commentPhotoURL(c domain.PostComment) string {
	for _, a := range c.Attachments {
		if strings.HasPrefix(strings.ToLower(a.MimeType), "image/") && a.URL != "" {
			return a.URL
		}
	}
	return ""
}
