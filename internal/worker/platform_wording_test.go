package worker

import (
	"context"
	"errors"
	"net/http"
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
