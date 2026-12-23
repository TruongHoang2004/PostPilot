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
		f.wantTexts(t,
			"✅ [PostPilot] Đã đăng bài\n\nStudio: My Studio\nNội dung: hello world\nPostPilot: "+post.ID+" (https://studio.example)\nBình luận: 0/1 đã đăng",
			"🚨 [PostPilot] Bình luận tự động lỗi\n\nStudio: My Studio\nBài: "+post.ID+" (https://studio.example)\n\n#1 “first”: comment refused\n\nBài vẫn đã đăng. Mở bài trong PostPilot và bấm \"Thử lại bình luận lỗi\".")
	})
	t.Run("token invalid while publishing", func(t *testing.T) {
		f := newStubPlatformFixture(t, stubPlatformError{tokenInvalid: true})
		post := f.post(t)
		if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
			t.Fatal("want a publish error")
		}
		f.wantTexts(t,
			"🚨 [PostPilot] Token Studio hết hạn khi đăng bài\n\nStudio: My Studio (s1, TESTPLAT)\nBài: "+post.ID+" (https://studio.example)\nLỗi: stub failure\n\nCần kết nối lại TestPlat cho Studio này.",
			"🚨 [PostPilot] Đăng bài thất bại\n\nStudio: My Studio (s1)\nBài: "+post.ID+" (https://studio.example)\nNội dung: hello world\nLần thử: 1/3\nLỗi: stub failure")
	})
	t.Run("token health check", func(t *testing.T) {
		f := newStubPlatformFixture(t, nil)
		f.scheduler().CheckAllChannelTokens(f.ctx)
		f.wantTexts(t, "🚨 [PostPilot] Token Studio hết hạn hoặc bị thu hồi\n\nStudio: My Studio (s1, TESTPLAT)\nToken không còn hợp lệ. Cần kết nối lại TestPlat cho Studio này trong PostPilot.")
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
