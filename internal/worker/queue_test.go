package worker

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/notifier"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// uploadPostByID is ProcessPostByID in one of the upload workers.
func (p *Processor) uploadPostByID(ctx context.Context, id string) error {
	post, err := p.store.GetPostByID(ctx, id)
	if err != nil {
		return err
	}
	if post.Status == domain.PostStatusScheduled || post.Status == domain.PostStatusFailed {
		if post, err = p.store.QueuePost(ctx, id, post.PublishRun, post.ScheduledAt); err != nil {
			return err
		}
	}
	job := post.Job(time.Now())
	job.QueueTier = domain.QueueTierUpload
	return p.ProcessJob(ctx, job)
}

func (f *messageFixture) processorOn(queue *redis.Client) *Processor {
	return NewProcessor(f.cfg, f.store, queue, testCreds(f.store, f.cipher, f.registry), f.registry, f.notif, f.logger).WithMedia(clipShelf())
}

func (f *messageFixture) wantDepths(t *testing.T, queue *redis.Client, fast, heavy, upload int) {
	t.Helper()
	for tier, want := range map[string]int{domain.QueueTierFast: fast, domain.QueueTierHeavy: heavy, domain.QueueTierUpload: upload} {
		if n, err := queue.QueueDepth(f.ctx, tier); err != nil || n != want {
			t.Fatalf("%s: %d jobs, %v, want %d", tier, n, err, want)
		}
	}
}

// A post is stored with the tier of its media, and so is every job of it. A worker of that tier passes it on.
func TestJobMovesToTheUploadQueue(t *testing.T) {
	calls := 0
	f := newClipFixture(t, func(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
		calls++
		return &domain.PublishResult{ExternalPostID: "v1"}, nil
	})
	queue := redis.NewInMemoryClient()
	p := f.processorOn(queue)
	post := f.postIn(t, domain.PostStatusQueued, 0, clip(clipURL))
	if post.QueueTier != domain.QueueTierHeavy {
		t.Fatalf("stored tier %s", post.QueueTier)
	}
	pushed := post.Job(time.Now())
	pushed.Anew = true
	if err := p.ProcessJob(f.ctx, pushed); err != nil || calls != 0 {
		t.Fatalf("%v, %d calls", err, calls)
	}
	f.wantDepths(t, queue, 0, 0, 1)
	if got, _ := f.store.GetPostByID(f.ctx, post.ID); got.Status != domain.PostStatusQueued || got.PublishRun != post.PublishRun || got.QueueTier != domain.QueueTierHeavy {
		t.Fatalf("passing on has changed the post: %s, tier %s", got.Status, got.QueueTier)
	}
	job, err := queue.DequeuePublishJob(f.ctx, domain.QueueTierUpload, 0)
	if err != nil || job.QueueTier != domain.QueueTierUpload || job.RunID != post.PublishRun || job.OrganizationID != post.OrganizationID || job.PostID != post.ID || !job.Anew {
		t.Fatalf("job %+v, %v", job, err)
	}
	if err := p.ProcessJob(f.ctx, *job); err != nil || calls != 1 {
		t.Fatalf("%v, %d calls", err, calls)
	}
	// The job recovery has pushed meanwhile, and one that was already passed on, are dropped.
	for _, tier := range []string{domain.QueueTierHeavy, domain.QueueTierUpload} {
		job.QueueTier = tier
		if err := p.ProcessJob(f.ctx, *job); err != nil || calls != 1 {
			t.Fatalf("%s: %v, %d calls", tier, err, calls)
		}
	}
	f.wantDepths(t, queue, 0, 0, 0)
}

// A job that cannot be passed on is gone, but its post is not: recovery finds it.
func TestJobThatIsLostOnTheWay(t *testing.T) {
	f := newClipFixture(t, func(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
		return nil, errors.New("must not be called")
	})
	post := f.postIn(t, domain.PostStatusQueued, 0, clip(clipURL))
	if err := f.processorOn(redis.NewClient("127.0.0.1:1", "", 0)).ProcessJob(f.ctx, post.Job(time.Now())); err == nil {
		t.Fatal("no error")
	}
	if got, _ := f.store.GetPostByID(f.ctx, post.ID); got.Status != domain.PostStatusQueued || got.PublishRun != post.PublishRun {
		t.Fatalf("the post is %s", got.Status)
	}
	queue := redis.NewInMemoryClient()
	p := f.processorOn(queue)
	p.limits.Ages.Queued = -time.Second // every queued post counts as abandoned
	if err := p.RecoverAll(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.wantDepths(t, queue, 0, 1, 0)
	job, err := queue.DequeuePublishJob(f.ctx, domain.QueueTierHeavy, 0)
	if err != nil || !job.Fits(post) {
		t.Fatalf("job %+v, %v", job, err)
	}
}

// Uploads take their own places only: a video of another platform is published while they are all taken, and further
// uploads wait for their turn.
func TestUploadsHoldUpNobody(t *testing.T) {
	uploading, finish := make(chan string, 9), make(chan struct{})
	f := newClipFixture(t, func(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
		uploading <- req.Post.Content
		<-finish
		return &domain.PublishResult{ExternalPostID: "v1"}, nil
	})
	f.notif = notifier.NewTelegramNotifier("", "", f.logger) // the fixture takes one message at a time
	clips := f.channel
	uploads, err := f.registry.Get("CLIPPLAT")
	if err != nil {
		t.Fatal(err)
	}
	if f.registry, err = domain.NewPublisherRegistry(uploads, &videoPlatform{}); err != nil {
		t.Fatal(err)
	}
	enc, _ := f.cipher.Encrypt("token")
	page, err := f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "B", ExternalID: "b1", Name: "b1", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	queue := redis.NewInMemoryClient()
	push := func(channel *domain.Channel, content string) *domain.Post {
		f.channel = channel
		post := f.postIn(t, domain.PostStatusQueued, 0, func(p *domain.Post) { clip(clipURL)(p); p.Content = content })
		if err := queue.EnqueuePublishJob(f.ctx, post.Job(time.Now())); err != nil {
			t.Fatal(err)
		}
		return post
	}
	published := func(post *domain.Post) bool {
		got, err := f.store.GetPostByID(f.ctx, post.ID)
		return err == nil && got.Status == domain.PostStatusPublished
	}
	eventually := func(what string, reached func() bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !reached(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not within 10 seconds: %s", what)
			}
		}
	}

	first, second, third := push(clips, "1"), push(clips, "2"), push(clips, "3")
	video := push(page, "video")
	p := f.processorOn(queue)
	ctx, stop := context.WithCancel(f.ctx)
	defer stop()
	p.Start(ctx)
	eventually("two uploads", func() bool { return len(uploading) == 2 })
	eventually("the other video is out", func() bool { return published(video) })
	eventually("the third upload waits in its queue", func() bool {
		n, _ := queue.QueueDepth(f.ctx, domain.QueueTierUpload)
		return n == 1
	})
	if len(uploading) != 2 {
		t.Fatalf("%d uploads at once", len(uploading))
	}
	close(finish)
	eventually("every upload is out", func() bool { return published(first) && published(second) && published(third) })
	stop()
	p.Stop()
}

// videoPlatform fetches its videos itself and publishes them at once.
type videoPlatform struct{ clipPlatform }

func (*videoPlatform) Platform() domain.PlatformType { return "B" }
func (*videoPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "B", DisplayName: "B", AccountNoun: "Kênh", MediaTypes: []string{domain.MediaTypeVideo}}
}
func (*videoPlatform) Publish(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
	return &domain.PublishResult{ExternalPostID: "b1"}, nil
}

// Without a platform whose files PostPilot sends, nobody reads the upload queue.
func TestNoUploadWorkersWithoutUploads(t *testing.T) {
	f := newMessageFixture(t, noGraph(t))
	queue := redis.NewInMemoryClient()
	for _, tier := range []string{domain.QueueTierFast, domain.QueueTierHeavy, domain.QueueTierUpload} {
		if err := queue.EnqueuePublishJob(f.ctx, domain.PublishJobPayload{PostID: "gone", OrganizationID: domain.DefaultOrganizationID, QueueTier: tier}); err != nil {
			t.Fatal(err)
		}
	}
	p := f.processorOn(queue)
	ctx, stop := context.WithCancel(f.ctx)
	defer stop()
	p.Start(ctx)
	depths := func() []int {
		var all []int
		for _, tier := range []string{domain.QueueTierFast, domain.QueueTierHeavy, domain.QueueTierUpload} {
			n, _ := queue.QueueDepth(f.ctx, tier)
			all = append(all, n)
		}
		return all
	}
	for end := time.Now().Add(5 * time.Second); !slices.Equal(depths(), []int{0, 0, 1}); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("depths %v", depths())
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := depths(); !slices.Equal(got, []int{0, 0, 1}) {
		t.Fatalf("depths %v", got)
	}
	stop()
	p.Stop()
}
