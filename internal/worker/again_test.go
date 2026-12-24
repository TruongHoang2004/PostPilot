package worker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// sendAgain runs a post whose publication is not confirmed as an approver sends it again, and returns it as it is then.
func (f *messageFixture) sendAgain(t *testing.T, p *Processor, id string) *domain.Post {
	t.Helper()
	post, err := f.store.GetPostByID(f.ctx, id)
	if err != nil || !post.MayGiveUp() {
		t.Fatalf("set-up: %+v, %v", post, err)
	}
	queued, err := f.store.QueuePost(f.ctx, id, post.PublishRun, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	job := queued.Job(time.Now())
	job.QueueTier, job.Anew = domain.QueueTierUpload, true
	f.texts = nil
	_ = p.ProcessJob(f.ctx, job)
	if post, err = f.store.GetPostByID(f.ctx, id); err != nil {
		t.Fatal(err)
	}
	return post
}

var notConfirmed = domain.RunFailure{NewRun: "ended", RetryCount: 1, Message: domain.NotConfirmedMessage}

// The platform still does not confirm, but another publication cannot be started: the post stays as it was, and operators
// read why.
func TestNoNewStart(t *testing.T) {
	ends := time.Now().Add(3 * time.Hour)
	for _, tc := range []struct {
		name, reason string
		arrange      func(t *testing.T, f *limitFixture)
		share        int
	}{
		{"platform held", "hết lượt hôm nay", func(t *testing.T, f *limitFixture) { f.hold(t, platformHold(*f.a1), ends, "hết lượt hôm nay") }, 5},
		{"channel held", "kênh", func(t *testing.T, f *limitFixture) { f.hold(t, channelHold(*f.a1), ends, "kênh") }, 5},
		{"share used up", shareOfA, func(*testing.T, *limitFixture) {}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLimitFixture(t)
			f.use(t, &sharingPlatform{busyPlatform: f.a, share: tc.share, period: "p", ends: ends})
			f.a.answer = func(domain.PublishRequest) (*domain.PublishResult, error) {
				return &domain.PublishResult{Pending: true}, nil
			}
			before := f.ended(t, f.a1, notConfirmed, domain.PublishHandle{"id": "first"}, nil)
			tc.arrange(t, f)
			post := f.sendAgain(t, f.limitedProcessor(), before.ID)
			if !post.MayGiveUp() || post.OutcomeUnknown || post.NextRetryAt != nil || post.RetryCount != 1 || len(f.a.resumed) != 1 || len(f.a.started) != 0 {
				t.Fatalf("%s %q after %d questions and %d starts", post.Status, post.LastErrorMessage, len(f.a.resumed), len(f.a.started))
			}
			if want := "⚠️ Chưa rõ đã đăng hay chưa · a1\nLý do: " + tc.reason + "\n"; len(f.texts) != 1 || !strings.HasPrefix(f.texts[0], want) {
				t.Fatalf("operators read %q, want %q", f.texts, want)
			}
		})
	}
}

func TestSentAgainWithoutItsFile(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*shelf)
		reason string
	}{
		"gone":      {func(s *shelf) { delete(s.files, "uploads/clip.mp4") }, "không tìm thấy tệp của bài trong PostPilot"},
		"exchanged": {func(s *shelf) { s.written = time.Now().Add(time.Hour) }, "tệp của bài bị thay sau khi duyệt"},
	} {
		t.Run(name, func(t *testing.T) {
			starts := 0
			f := newClipFixture(t, func(_ context.Context, req domain.PublishRequest) (*domain.PublishResult, error) {
				if len(req.Handle) == 0 {
					starts++
				}
				return &domain.PublishResult{Pending: true}, nil
			})
			limited := &limitFixture{messageFixture: f}
			post := limited.ended(t, f.channel, notConfirmed, domain.PublishHandle{"id": "first"}, func(p *domain.Post) {
				clip(clipURL)(p)
				approved := time.Now()
				p.ReviewedAt = &approved
			})
			storage := clipShelf()
			tc.change(storage)
			got := f.sendAgain(t, f.processor().WithMedia(storage), post.ID)
			if !got.MayGiveUp() || got.OutcomeUnknown || starts != 0 {
				t.Fatalf("%s %q after %d starts", got.Status, got.LastErrorMessage, starts)
			}
			if len(f.texts) != 1 || !strings.Contains(f.texts[0], "Lý do: "+tc.reason) {
				t.Fatalf("operators read %q", f.texts)
			}
			if got = f.sendAgain(t, f.processor().WithMedia(clipShelf()), post.ID); starts != 1 || !got.OutcomeUnknown {
				t.Fatalf("with its file: %s %q after %d starts", got.Status, got.LastErrorMessage, starts)
			}
		})
	}
}
