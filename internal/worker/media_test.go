package worker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
)

// clipPlatform publishes only files uploaded to PostPilot, and the worker sends them; publish is its Publish method.
type clipPlatform struct {
	publish func(context.Context, domain.PublishRequest) (*domain.PublishResult, error)
}

func (*clipPlatform) Platform() domain.PlatformType { return "CLIPPLAT" }
func (*clipPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "CLIPPLAT", DisplayName: "ClipPlat", AccountNoun: "Kênh", MediaTypes: []string{domain.MediaTypeVideo, domain.MediaTypeImage}, OwnMediaOnly: true, SendsFiles: true}
}
func (p *clipPlatform) Publish(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
	return p.publish(ctx, req)
}
func (*clipPlatform) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return &domain.TokenHealthResult{IsValid: true}, nil
}

// shelf is a storage: files by key, all written at the same time.
type shelf struct {
	files   map[string]string
	written time.Time
	encoded bool
	err     error
}

func (s *shelf) Stat(_ context.Context, key string) (domain.MediaInfo, error) {
	data, ok := s.files[key]
	switch {
	case s.err != nil:
		return domain.MediaInfo{}, s.err
	case !ok:
		return domain.MediaInfo{}, domain.ErrMediaNotFound
	}
	return domain.MediaInfo{Size: int64(len(data)), Modified: s.written, Version: "v1", Encoded: s.encoded}, nil
}

func (s *shelf) Open(ctx context.Context, key string, offset int64) (*domain.MediaStream, error) {
	info, err := s.Stat(ctx, key)
	if err != nil {
		return nil, err
	}
	return &domain.MediaStream{MediaInfo: info, Body: io.NopCloser(strings.NewReader(s.files[key][offset:]))}, nil
}

func (s *shelf) Address(key string) string { return "https://now.example/" + key }

func clipShelf() *shelf {
	return &shelf{files: map[string]string{"uploads/clip.mp4": "0123456789", "uploads/other.mp4": "another one", "uploads/theirs.mp4": "theirs"}, written: time.Now().Add(-time.Hour)}
}

const (
	clipURL   = "https://media.example/uploads/clip.mp4"
	otherURL  = "https://media.example/uploads/other.mp4"
	theirsURL = "https://media.example/uploads/theirs.mp4"
)

type mediaLookupFails struct{ database.Store }

func (mediaLookupFails) FindMediaAssets(context.Context, []string) ([]domain.MediaAsset, error) {
	return nil, errors.New("pq: secret detail")
}

// newClipFixture has a channel of ClipPlat, two files of its workspace and one of another workspace.
func newClipFixture(t *testing.T, publish func(context.Context, domain.PublishRequest) (*domain.PublishResult, error)) *messageFixture {
	t.Helper()
	f := newMessageFixture(t, noGraph(t))
	registry, err := domain.NewPublisherRegistry(&clipPlatform{publish})
	if err != nil {
		t.Fatal(err)
	}
	f.registry = registry
	enc, _ := f.cipher.Encrypt("token")
	if f.channel, err = f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "CLIPPLAT", ExternalID: "c1", Name: "Clips", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true}); err != nil {
		t.Fatal(err)
	}
	stranger := domain.WithTenantContext(context.Background(), &domain.TenantContext{OrganizationID: "11111111-1111-4111-8111-111111111111"})
	for url, owner := range map[string]context.Context{clipURL: f.ctx, otherURL: f.ctx, theirsURL: stranger} {
		if _, err := f.store.CreateMediaAsset(owner, &domain.MediaAsset{StorageKey: strings.TrimPrefix(url, "https://media.example/"), PublicURL: url, MimeType: "video/mp4", FileSizeBytes: 1}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func clip(urls ...string) func(*domain.Post) {
	return func(p *domain.Post) { p.MediaType, p.MediaURLs = domain.MediaTypeVideo, urls }
}

func (f *messageFixture) publishClip(t *testing.T, storage *shelf, post *domain.Post) error {
	t.Helper()
	p := f.processor()
	if storage != nil {
		p.WithMedia(storage)
	}
	return p.uploadPostByID(f.ctx, post.ID)
}

func TestAdapterReadsTheFilesOfThePost(t *testing.T) {
	var got []string
	storage := clipShelf()
	read := func(ctx context.Context, req domain.PublishRequest, url string, offset int64) {
		stream, err := req.OpenMedia(ctx, url, offset)
		if err != nil {
			got = append(got, err.Error())
			return
		}
		defer stream.Body.Close()
		data, _ := io.ReadAll(stream.Body)
		got = append(got, string(data))
		if stream.Size != 10 || stream.Version != "v1" {
			t.Errorf("%+v", stream.MediaInfo)
		}
	}
	f := newClipFixture(t, func(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
		read(ctx, req, clipURL, 0)
		read(ctx, req, clipURL, 7)
		read(ctx, req, otherURL, 0) // of the workspace, but not of this post
		read(ctx, req, theirsURL, 0)
		storage.err = errors.New("dial tcp 10.0.0.1:443: refused")
		read(ctx, req, clipURL, 0)
		return &domain.PublishResult{ExternalPostID: "v1"}, nil
	})
	if err := f.publishClip(t, storage, f.postIn(t, domain.PostStatusScheduled, 0, clip(clipURL))); err != nil {
		t.Fatal(err)
	}
	if want := []string{"0123456789", "789", domain.ErrMediaNotFound.Error(), domain.ErrMediaNotFound.Error(), errMediaUnread.Error()}; !slices.Equal(got, want) {
		t.Fatalf("read %q, want %q", got, want)
	}
}

// A post whose file is not there, not the workspace's own or not the approved one never reaches the platform.
func TestMediaThatIsNotPublished(t *testing.T) {
	const text = "❌ Đăng lỗi · Clips\nKhâu: Kiểm tra nội dung\nLý do: "
	calls := 0
	f := newClipFixture(t, func(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
		calls++
		return nil, errors.New("must not be called")
	})
	logs := &strings.Builder{}
	f.logger = slog.New(slog.NewTextHandler(logs, nil))
	approved := func(ago time.Duration) func(*domain.Post) {
		return func(p *domain.Post) {
			at := time.Now().Add(-ago)
			p.MediaType, p.MediaURLs, p.ReviewedAt, p.ReviewedBy = domain.MediaTypeVideo, []string{clipURL}, &at, "approver"
		}
	}
	unfinished := clipShelf()
	delete(unfinished.files, "uploads/clip.mp4")
	oneOfTwo := clipShelf()
	delete(oneOfTwo.files, "uploads/other.mp4")
	exchangedNow, encoded, broken := clipShelf(), clipShelf(), clipShelf()
	exchangedNow.written, exchangedNow.encoded, encoded.encoded = time.Now().Add(time.Minute), true, true
	broken.err = errors.New("storage read: status 503")
	for name, tc := range map[string]struct {
		post    func(*domain.Post)
		storage *shelf
		want    error
		reason  string
	}{
		"another workspace's":         {clip(theirsURL), clipShelf(), domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"one is another workspace's":  {clip(clipURL, theirsURL), clipShelf(), domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"from the web":                {clip("https://elsewhere.example/clip.mp4"), clipShelf(), domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"with a query":                {clip(clipURL + "?v=2"), clipShelf(), domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"never uploaded":              {clip(clipURL), unfinished, domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"one of two was not uploaded": {clip(clipURL, otherURL), oneOfTwo, domain.ErrMediaNotFound, "không tìm thấy tệp của bài trong PostPilot"},
		"exchanged":                   {approved(-30 * time.Second), exchangedNow, domain.ErrMediaChanged, "tệp của bài bị thay sau khi duyệt"},
		"stored encoded":              {approved(-30 * time.Second), encoded, errMediaUnread, "chưa đọc được tệp của bài"},
		"no storage":                  {clip(clipURL), nil, errNoStorage, "PostPilot chưa cấu hình nơi lưu tệp"},
		"storage down":                {clip(clipURL), broken, errMediaUnread, "chưa đọc được tệp của bài"},
	} {
		t.Run(name, func(t *testing.T) {
			f.texts = nil
			logs.Reset()
			post := f.postIn(t, domain.PostStatusScheduled, 0, tc.post)
			if err := f.publishClip(t, tc.storage, post); !errors.Is(err, tc.want) {
				t.Fatalf("got %v", err)
			}
			// The post says the same as for a storage that is down; only the log names the header (docs/OPERATIONS_RUNBOOK.md).
			if named := strings.Contains(logs.String(), "stored with a Content-Encoding"); named != (name == "stored encoded") {
				t.Errorf("log names the header: %t\n%s", named, logs)
			}
			want := attempt{status: "FAILED", message: tc.reason + " (" + tc.want.Error() + ")"}
			if tc.want == errMediaUnread { // tried again
				want.retries, want.next = 1, time.Minute
			} else {
				want.texts = []string{text + tc.reason}
			}
			f.wantAttempt(t, post.ID, want)
		})
	}
	t.Run("the database does not answer", func(t *testing.T) {
		f.texts = nil
		post := f.postIn(t, domain.PostStatusScheduled, 0, clip(clipURL))
		p := f.processor().WithMedia(clipShelf())
		p.store = mediaLookupFails{f.store}
		if err := p.uploadPostByID(f.ctx, post.ID); !errors.Is(err, errMediaUnread) {
			t.Fatalf("got %v", err)
		}
		f.wantAttempt(t, post.ID, attempt{status: "FAILED", retries: 1, next: time.Minute, message: "chưa đọc được tệp của bài (" + errMediaUnread.Error() + ")"})
	})
	if calls != 0 {
		t.Fatalf("%d calls", calls)
	}
}

func TestExchangedMedia(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 25, 10, minute, 0, 0, time.UTC) }
	approved := at(5)
	for name, tc := range map[string]struct {
		approved *time.Time
		added    time.Time
		written  time.Time
		want     bool
	}{
		"written before the approval":         {&approved, at(0), at(2), false},
		"written at the approval":             {&approved, at(0), at(5), false},
		"written again after it":              {&approved, at(0), at(12), true},
		"upload finished after it":            {&approved, at(5), at(6), true},
		"another file, added after it":        {&approved, at(6), at(7), false},
		"a post that did not need a decision": {nil, at(0), at(12), false},
	} {
		if got := exchanged(&domain.Post{ReviewedAt: tc.approved}, domain.MediaAsset{CreatedAt: tc.added}, tc.written); got != tc.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// The file is exchanged while the adapter reads it part by part: it does not get a further part.
func TestMediaExchangedAtTheLastMoment(t *testing.T) {
	storage := clipShelf()
	var got []error
	f := newClipFixture(t, func(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
		for _, offset := range []int64{0, 0, 7} {
			_, err := req.OpenMedia(ctx, clipURL, offset)
			got = append(got, err)
			storage.written = time.Now().Add(time.Hour)
		}
		return nil, got[2]
	})
	at := time.Now().Add(time.Minute)
	post := f.postIn(t, domain.PostStatusScheduled, 0, func(p *domain.Post) {
		p.MediaType, p.MediaURLs, p.ReviewedAt, p.ReviewedBy = domain.MediaTypeVideo, []string{clipURL}, &at, "approver"
	})
	if err := f.publishClip(t, storage, post); err == nil || !slices.Equal(got, []error{nil, domain.ErrMediaChanged, domain.ErrMediaChanged}) {
		t.Fatalf("%v, the adapter got %v", err, got)
	}
}

// describedAs is ClipPlat with another description.
type describedAs struct {
	clipPlatform
	desc domain.PlatformDescriptor
}

func (p *describedAs) Describe() domain.PlatformDescriptor { return p.desc }

// A platform that fetches a file itself may have an exchanged one, and the post can be out before anybody was told.
func TestExchangeIsNamedWithThePostThatIsOut(t *testing.T) {
	const warning = "⚠️ Tệp bị thay sau khi duyệt, xem lại video đã đăng"
	fetches := domain.PlatformDescriptor{OwnMediaOnly: true}
	for name, tc := range map[string]struct {
		desc         domain.PlatformDescriptor
		handle       domain.PublishHandle
		remark, want string
	}{
		"nobody was told":                {desc: fetches, want: warning},
		"the adapter has a remark":       {desc: fetches, remark: "Riêng tư", want: "Riêng tư\n" + warning},
		"the operators were told before": {desc: fetches, handle: domain.PublishHandle{toldKey: ""}},
		"the worker has sent the file":   {desc: domain.PlatformDescriptor{OwnMediaOnly: true, SendsFiles: true}},
		"it takes files from everywhere": {},
	} {
		t.Run(name, func(t *testing.T) {
			f, storage, approved := newClipFixture(t, nil), clipShelf(), time.Now().Add(time.Minute)
			storage.written = approved.Add(time.Minute)
			p := f.processor()
			p.WithMedia(storage)
			outcome := &domain.PublishResult{Remark: tc.remark}
			p.remarkExchange(f.ctx, &run{post: &domain.Post{MediaURLs: []string{clipURL}, ReviewedAt: &approved}, handle: tc.handle}, &describedAs{desc: tc.desc}, outcome)
			if outcome.Remark != tc.want {
				t.Errorf("the message has %q, want %q", outcome.Remark, tc.want)
			}
		})
	}
}

// What the worker's own check has not seen comes up when the adapter opens the file: the post ends the same way.
func TestMediaThatCannotBeOpened(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*shelf)
		reason string
		want   attempt
	}{
		"storage down": {func(s *shelf) { s.err = errors.New("storage read: status 503") }, "chưa đọc được tệp của bài", attempt{retries: 1, next: time.Minute}},
		"gone":         {func(s *shelf) { clear(s.files) }, "không tìm thấy tệp của bài trong PostPilot", attempt{retries: 1}},
		"exchanged":    {func(s *shelf) { s.written = time.Now().Add(time.Hour) }, "tệp của bài bị thay sau khi duyệt", attempt{retries: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			storage := clipShelf()
			var cause error
			f := newClipFixture(t, func(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
				tc.change(storage)
				_, cause = req.OpenMedia(ctx, clipURL, 0)
				return nil, cause
			})
			post := f.postIn(t, domain.PostStatusScheduled, 0, func(p *domain.Post) {
				at := time.Now()
				p.MediaType, p.MediaURLs, p.ReviewedAt, p.ReviewedBy = domain.MediaTypeVideo, []string{clipURL}, &at, "approver"
			})
			if err := f.publishClip(t, storage, post); err == nil || cause == nil {
				t.Fatalf("%v, the adapter got %v", err, cause)
			}
			tc.want.status, tc.want.message = domain.PostStatusFailed, tc.reason+" ("+cause.Error()+")"
			if tc.want.next == 0 {
				tc.want.texts = []string{"❌ Đăng lỗi · Clips\nKhâu: Kiểm tra nội dung\nLý do: " + tc.reason}
			}
			f.wantAttempt(t, post.ID, tc.want)
		})
	}
}

// A publication that is open at the platform may be past the point where it needs the file. If it does need it, the
// adapter hears why it cannot have it.
func TestOpenPublicationGoesOnWithoutItsFile(t *testing.T) {
	for url, want := range map[string]error{"https://media.example/uploads/gone.mp4": domain.ErrMediaNotFound, clipURL: errNoStorage} {
		var handles []domain.PublishHandle
		var read error
		f := newClipFixture(t, func(ctx context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
			handles = append(handles, req.Handle)
			_, read = req.OpenMedia(ctx, url, 0)
			if address, err := req.MediaAddress(ctx, url); address != "" || !errors.Is(err, want) {
				t.Errorf("its address: %q, %v", address, err)
			}
			return &domain.PublishResult{ExternalPostID: "v1"}, nil
		})
		post := f.postIn(t, domain.PostStatusQueued, 0, clip(url))
		sealed, err := testCreds(f.store, f.cipher, f.registry).SealHandle(f.ctx, post, domain.PublishHandle{"video": "v1"})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if _, err := f.store.StartPost(f.ctx, post.ID, post.PublishRun, "earlier"); err != nil {
			t.Fatal(err)
		}
		if err := f.store.SavePublishHandle(f.ctx, post.ID, "earlier", sealed); err != nil {
			t.Fatal(err)
		}
		if err := f.store.MarkPostFailedOrRetry(f.ctx, post.ID, "earlier", domain.RunFailure{RetryCount: 1, NextRetryAt: &now}); err != nil {
			t.Fatal(err)
		}
		if err := f.publishClip(t, nil, post); err != nil || len(handles) != 1 || handles[0]["video"] != "v1" || !errors.Is(read, want) {
			t.Fatalf("%v, handles %v, the file: %v", err, handles, read)
		}
	}
}

// The API process reads no files: every post of such a platform goes to the queue.
func TestDirectPublishLeavesFilesToTheWorker(t *testing.T) {
	calls := 0
	f := newClipFixture(t, func(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
		calls++
		return &domain.PublishResult{ExternalPostID: "v1"}, nil
	})
	p := NewProcessor(f.cfg, f.store, redis.NewInMemoryClient(), testCreds(f.store, f.cipher, f.registry), f.registry, f.notif, f.logger).WithMedia(clipShelf())
	for _, mediaType := range []string{domain.MediaTypeVideo, domain.MediaTypeImage} {
		post := f.postIn(t, domain.PostStatusQueued, 0, func(p *domain.Post) { p.MediaType, p.MediaURLs = mediaType, []string{clipURL} })
		if err := p.PublishDirect(f.ctx, post); !errors.Is(err, ErrNotStarted) || calls != 0 {
			t.Fatalf("%s: %v, %d calls", mediaType, err, calls)
		}
		if got, _ := f.store.GetPostByID(f.ctx, post.ID); got.Status != domain.PostStatusQueued || got.PublishRun != post.PublishRun {
			t.Fatalf("%s: the post is %s", mediaType, got.Status)
		}
	}
	// The platform may be set up in the worker only.
	none, err := domain.NewPublisherRegistry()
	if err != nil {
		t.Fatal(err)
	}
	post := f.postIn(t, domain.PostStatusQueued, 0, clip(clipURL))
	if err := NewProcessor(f.cfg, f.store, redis.NewInMemoryClient(), testCreds(f.store, f.cipher, none), none, f.notif, f.logger).PublishDirect(f.ctx, post); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("a platform that is not set up here: %v", err)
	}
	if got, _ := f.store.GetPostByID(f.ctx, post.ID); got.Status != domain.PostStatusQueued || got.PublishRun != post.PublishRun {
		t.Fatalf("a platform that is not set up here: the post is %s", got.Status)
	}
}
