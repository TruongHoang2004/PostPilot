package worker

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

type stubPlatformError struct{ tokenInvalid bool }

func (e stubPlatformError) Error() string        { return "stub failure" }
func (e stubPlatformError) ErrorCode() int       { return 7 }
func (e stubPlatformError) Subcode() int         { return 0 }
func (e stubPlatformError) IsRetryable() bool    { return false }
func (e stubPlatformError) IsTokenInvalid() bool { return e.tokenInvalid }
func (e stubPlatformError) IsRateLimited() bool  { return false }

// stubPlatform supports comments but offers no permalink.
type stubPlatform struct{ publishErr error }

func (stubPlatform) Platform() domain.PlatformType { return "TESTPLAT" }
func (stubPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "TESTPLAT", DisplayName: "TestPlat", AccountNoun: "Studio", MediaTypes: []string{domain.MediaTypeNone}, Comments: true}
}
func (s stubPlatform) Publish(context.Context, domain.PublishRequest) (*domain.PublishResult, error) {
	if s.publishErr != nil {
		return nil, s.publishErr
	}
	return &domain.PublishResult{ExternalPostID: "ext-1"}, nil
}
func (stubPlatform) VerifyToken(context.Context, string) (*domain.TokenHealthResult, error) {
	return &domain.TokenHealthResult{IsValid: false}, nil
}
func (stubPlatform) Comment(context.Context, domain.CommentRequest) (*domain.CommentResult, error) {
	return nil, errors.New("comment refused")
}

func newStubPlatformFixture(t *testing.T, publishErr error) *messageFixture {
	t.Helper()
	f := newMessageFixture(t, func(http.ResponseWriter, *http.Request) { t.Error("Graph API must not be called") })
	registry, err := domain.NewPublisherRegistry(stubPlatform{publishErr})
	if err != nil {
		t.Fatal(err)
	}
	f.registry = registry
	if err := f.store.DeleteChannel(f.ctx, f.channel.ID); err != nil {
		t.Fatal(err)
	}
	enc, _ := f.cipher.Encrypt("token")
	f.channel, err = f.store.UpsertChannel(f.ctx, &domain.Channel{Platform: "TESTPLAT", ExternalID: "s1", Name: "My Studio", EncryptedAccessToken: enc, TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Every notification site must take its wording from the descriptor, and omit the link line when the
// platform offers no permalink.
func TestOperatorMessagesUseThePlatformWording(t *testing.T) {
	t.Run("published with a failed comment", func(t *testing.T) {
		f := newStubPlatformFixture(t, nil)
		post := f.post(t, "first")
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err != nil {
			t.Fatal(err)
		}
		f.wantTexts(t, "⚠️ Đã đăng · My Studio\nBình luận: 0/1\nLỗi bình luận 1: comment refused")
	})
	t.Run("token invalid while publishing", func(t *testing.T) {
		f := newStubPlatformFixture(t, stubPlatformError{tokenInvalid: true})
		post := f.post(t)
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
			t.Fatal("want a publish error")
		}
		f.wantTexts(t, "❌ Đăng lỗi · My Studio\nKhâu: Kiểm tra nội dung\nLý do: Studio mất kết nối, cần kết nối lại TestPlat")
	})
	t.Run("token health check", func(t *testing.T) {
		f := newStubPlatformFixture(t, nil)
		f.scheduler().CheckAllChannelTokens(f.ctx)
		f.wantTexts(t, "❌ Studio mất kết nối · My Studio\nCần kết nối lại TestPlat")
	})
}

// speechless is an error of an adapter that has no words of its own for it.
type speechless struct{ stubPlatformError }

func (speechless) OperatorText() string { return "" }

// Without words of the adapter the operators read what they read of an adapter that never has any.
func TestErrorsWithoutWordsOfTheAdapter(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"refused": {speechless{}, "❌ Đăng lỗi · My Studio\nKhâu: Kiểm tra nội dung\nLý do: stub failure (mã 7)"},
		"unknown": {errors.Join(domain.ErrOutcomeUnknown, speechless{}), "⚠️ Chưa rõ đã đăng hay chưa · My Studio\nLý do: TestPlat không trả lời rõ ràng\nKiểm tra Studio trước khi đăng lại"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newStubPlatformFixture(t, tc.err)
			_ = f.processor().ProcessPostByID(f.ctx, f.postIn(t, domain.PostStatusScheduled, 0, nil).ID)
			f.wantTexts(t, tc.want)
		})
	}
}

// When nobody knows whether a post came out, operators read what is known about the cause.
func TestReasonOfAnUnknownOutcome(t *testing.T) {
	const words = "BusyA chỉ nhận bài trong giờ hành chính"
	open, last := domain.PublishHandle{"session": "a session of the platform"}, domain.RunFailure{RetryCount: 2}
	for name, tc := range map[string]struct {
		handle domain.PublishHandle // open before the run, which is the last one
		before domain.RunFailure
		answer *domain.PublishResult
		err    error
		reason string
	}{
		"started, no answer":               {nil, last, nil, domain.ErrOutcomeUnknown, "BusyA không trả lời rõ ràng"},
		"started, words of the adapter":    {nil, last, nil, errors.Join(domain.ErrOutcomeUnknown, limitError{text: words}), words},
		"open, no answer":                  {open, last, nil, errors.New("connection reset"), "BusyA không trả lời rõ ràng"},
		"open, words of the adapter":       {open, last, nil, limitError{text: words}, words},
		"open, its file cannot be read":    {open, last, nil, errMediaUnread, "chưa đọc được tệp của bài"},
		"open, asked again, still working": {open, notConfirmed, &domain.PublishResult{Pending: true}, nil, "BusyA chưa xác nhận sau 24 giờ"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) { return tc.answer, tc.err }
			post := f.run(t, f.ended(t, f.a1, tc.before, tc.handle, nil))
			f.wantTexts(t, "⚠️ Chưa rõ đã đăng hay chưa · a1\nLý do: "+tc.reason+"\nKiểm tra Kênh trước khi đăng lại")
			if post.Status != domain.PostStatusFailed || post.NextRetryAt != nil {
				t.Fatalf("%s, next %v", post.Status, post.NextRetryAt)
			}
			if said := strings.Contains(post.LastErrorMessage, words+" ("); said != strings.Contains(name, "words") {
				t.Fatalf("the authors read %q", post.LastErrorMessage)
			}
		})
	}
	const interrupted = "\nLý do: PostPilot bị ngắt giữa lúc đăng\n"
	for name, tc := range map[string]struct {
		handle domain.PublishHandle
		result *domain.PublishResult
		want   string
	}{
		"open, PostPilot is stopped":             {open, called("", context.Canceled), "⚠️ Chưa rõ đã đăng hay chưa · a1" + interrupted + "Kiểm tra Kênh trước khi đăng lại"},
		"started, PostPilot is stopped":          {nil, called("", context.Canceled), "⚠️ Chưa rõ đã đăng hay chưa · a1" + interrupted + "Kiểm tra Kênh trước khi đăng lại"},
		"nothing was sent, PostPilot is stopped": {nil, nil, "❌ Đăng lỗi · a1\nKhâu: Kiểm tra nội dung" + interrupted + "Đã thử 3 lần"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLimitFixture(t)
			ctx, stop := context.WithCancel(f.ctx)
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
				stop()
				return tc.result, ctx.Err()
			}
			post, err := f.store.GetPostByID(f.ctx, f.ended(t, f.a1, last, tc.handle, nil).ID)
			if err != nil {
				t.Fatal(err)
			}
			queued, err := f.store.QueuePost(f.ctx, post.ID, post.PublishRun, post.ScheduledAt)
			if err != nil {
				t.Fatal(err)
			}
			_ = f.limitedProcessor().publish(ctx, queued, false)
			f.wantTexts(t, tc.want)
		})
	}
	t.Run("open, access refused although connected", func(t *testing.T) {
		f := newClipsFixture(t, "stale", false)
		post := (&limitFixture{messageFixture: f.messageFixture}).ended(t, f.channel, last, open, nil)
		_ = f.processor().ProcessPostByID(f.ctx, post.ID)
		f.wantTexts(t, "⚠️ Chưa rõ đã đăng hay chưa · Kênh A\nLý do: Clips từ chối quyền truy cập của Studio\nKiểm tra Studio trước khi đăng lại")
		f.wantStatus(t, domain.TokenStatusActive)
	})
}

func TestWorkerConstructorsRefuseANilRegistry(t *testing.T) {
	for name, build := range map[string]func(){
		"processor": func() { NewProcessor(nil, nil, nil, nil, nil, nil, nil) },
		"scheduler": func() { NewScheduler(nil, nil, nil, nil, nil, nil, nil) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("want a panic")
				}
			}()
			build()
		})
	}
}
