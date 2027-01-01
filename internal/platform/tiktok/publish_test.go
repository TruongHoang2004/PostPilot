package tiktok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/tiktok/tiktoktest"
)

// post is one post of PostPilot, across several calls of Publish as the worker makes them.
type post struct {
	t       *testing.T
	adapter *Adapter
	post    *domain.Post
	handle  domain.PublishHandle
	noSave  error
	noFile  error
	token   string
}

func newPost(t *testing.T, a *Adapter) *post {
	return &post{t: t, adapter: a, token: tiktoktest.AccessToken, post: &domain.Post{Content: "Mô tả", MediaType: domain.MediaTypeVideo, MediaURLs: []string{"https://before.example/a.mp4"},
		PlatformOptions: domain.PlatformOptions{domain.PlatformTikTok: json.RawMessage(`{"mode":"inbox"}`)}}}
}

func (p *post) publish() (*domain.PublishResult, error) {
	p.t.Helper()
	result, err := p.adapter.Publish(p.t.Context(), domain.PublishRequest{AccessToken: p.token, Channel: domain.Channel{ExternalID: tiktoktest.Account}, Post: p.post, Handle: p.handle,
		SaveHandle: func(h domain.PublishHandle) error {
			if p.noSave == nil {
				p.handle = h
			}
			return p.noSave
		},
		MediaAddress: func(_ context.Context, address string) (string, error) {
			if address != p.post.MediaURLs[0] {
				p.t.Errorf("asked for %s", address)
			}
			return tiktoktest.VerifiedSite + "uploads/a%20b.mp4", p.noFile
		},
	})
	p.checkSecrets(result, err)
	return result, err
}

// checkSecrets looks for everything that must not leave the adapter.
func (p *post) checkSecrets(result *domain.PublishResult, err error) {
	p.t.Helper()
	texts := []string{fmt.Sprint(err), result.Remark}
	if e, ok := asAPIError(err); ok {
		texts = append(texts, e.OperatorText())
		if e.OperatorText() == "" {
			p.t.Errorf("operators read nothing about %v", err)
		}
	}
	for _, s := range result.Steps {
		texts = append(texts, s.Action, s.Stage, s.RequestSummary, s.RawResponse, fmt.Sprint(s.Error))
		if s.Stage == "" {
			p.t.Errorf("step %s has no stage", s.Action)
		}
	}
	for _, text := range texts {
		for _, secret := range []string{tiktoktest.AccessToken, "act.", "v_inbox", "secret", "127.0.0.1", "http://", "https://", "example"} {
			if strings.Contains(text, secret) {
				p.t.Errorf("%q holds %q", text, secret)
			}
		}
	}
}

// ask publishes again and expects no error.
func (p *post) ask() *domain.PublishResult {
	p.t.Helper()
	result, err := p.publish()
	if err != nil || len(result.Steps) != 1 {
		p.t.Fatalf("%+v, %v", result, err)
	}
	return result
}

func TestVideoGoesThroughTheInbox(t *testing.T) {
	server, a := newFakeTikTok(t)
	server.Moderating(true)
	p := newPost(t, a)

	started := p.ask()
	step := started.Steps[0]
	if !started.Pending || started.HandedOver || len(p.handle) != 1 || step.Action != "TIKTOK_INBOX_INIT" || step.Stage != "Gửi video lên TikTok" || step.HTTPStatus != 200 || step.RawResponse != `{"code":"ok","log_id":"20261225LOG"}` {
		t.Fatalf("started: %+v", started)
	}
	if videos := server.Videos(); len(videos) != 1 || videos[0].URL != "https://now.example/uploads/a%20b.mp4" || videos[0].ID != p.handle["publish_id"] {
		t.Fatalf("TikTok was asked to fetch %+v", videos)
	}
	if asked := p.ask(); !asked.Pending || asked.HandedOver || asked.Steps[0].Action != "TIKTOK_STATUS" || asked.Steps[0].Stage != "Kiểm tra trạng thái trên TikTok" || asked.Steps[0].RawResponse != `{"code":"ok","log_id":"20261225LOG","status":"PROCESSING_DOWNLOAD"}` {
		t.Fatalf("downloading: %+v", asked)
	}
	server.Work()
	if asked := p.ask(); !asked.Pending || !asked.HandedOver {
		t.Fatalf("in the inbox: %+v", asked)
	}
	server.PostAll(false)
	if asked := p.ask(); asked.Pending || !asked.PublishedWithoutID || asked.ExternalPostID != "" {
		t.Fatalf("posted, not moderated yet: %+v", asked)
	}
	server.Moderating(false)
	if asked := p.ask(); asked.Pending || asked.PublishedWithoutID || asked.ExternalPostID != "7400000000000000001" {
		t.Fatalf("posted: %+v", asked)
	}
	if got, want := server.Calls(), []string{"INIT", "STATUS", "STATUS", "STATUS", "STATUS"}; !slices.Equal(got, want) {
		t.Fatalf("calls %q", got)
	}
}

// The log id is the only free text of an answer that PostPilot keeps, and only if it looks like an id.
func TestLogIDHoldsNothingElse(t *testing.T) {
	for _, id := range []string{"https://now.example/uploads/a.mp4", tiktoktest.AccessToken, "v_inbox_url~v2.7300000000000000000", "two words", strings.Repeat("1", 65)} {
		server, a := newFakeTikTok(t)
		server.Break(func(string, int) *tiktoktest.Fault {
			return &tiktoktest.Fault{Status: 403, Body: fmt.Sprintf(`{"error":{"code":"invalid_param","log_id":%q}}`, id)}
		})
		if result, err := newPost(t, a).publish(); err == nil || len(result.Steps) != 1 || result.Steps[0].RawResponse != `{"code":"invalid_param"}` {
			t.Errorf("%q: %+v, %v", id, result, err)
		}
	}
}

// wanted is what the worker learns from an error.
type wanted struct {
	text  string
	code  int
	retry bool
	token bool
	wait  time.Duration
	taken bool // a person has to look
}

func (w wanted) check(t *testing.T, err error) {
	t.Helper()
	e, ok := asAPIError(err)
	if !ok {
		t.Fatalf("%v", err)
	}
	limit, limited := e.PublisherLimit()
	got := wanted{e.OperatorText(), e.ErrorCode(), e.IsRetryable(), e.IsTokenInvalid(), limit.Wait, errors.Is(err, domain.ErrOutcomeUnknown)}
	if got != w || limited != (w.wait > 0) || limited && limit.Scope != domain.LimitChannel || e.IsRateLimited() != limited || e.Subcode() != 0 {
		t.Fatalf("%v\n%+v, want\n%+v", err, got, w)
	}
}

const (
	refusedVideo = "TikTok từ chối video"
	noPermission = "Tài khoản thiếu quyền, cần kết nối lại TikTok"
	unclearText  = "TikTok không trả lời rõ ràng"
	downText     = "TikTok đang lỗi"
	silentText   = "TikTok không trả lời"
	accessText   = "TikTok từ chối quyền truy cập của Tài khoản"
)

// Only the words of this table say that TikTok has started nothing, whatever status comes with them.
func TestRefusedStart(t *testing.T) {
	for word, want := range map[string]wanted{
		"access_token_invalid":               {text: accessText, code: 401, token: true},
		"scope_not_authorized":               {text: noPermission, code: 401},
		"scope_permission_missed":            {text: noPermission, code: 400},
		"invalid_param":                      {text: refusedVideo, code: 400},
		"invalid_params":                     {text: refusedVideo, code: 400},
		"url_ownership_unverified":           {text: "TikTok chưa xác minh tên miền chứa video của PostPilot", code: 403},
		"spam_risk_user_banned_from_posting": {text: "TikTok đang cấm tài khoản đăng bài", code: 403},
		"spam_risk_too_many_pending_share":   {text: "đã có 5 video chờ đăng trong app TikTok", code: 403, wait: time.Hour},
		"spam_risk_too_many_posts":           {text: "tài khoản đã đạt giới hạn đăng của TikTok hôm nay", code: 403, wait: time.Hour},
		"reached_active_user_cap":            {text: "PostPilot đã đạt số tài khoản được đăng lên TikTok trong ngày", code: 403, wait: time.Hour},
		"rate_limit_exceeded":                {text: "TikTok đang nhận quá nhiều yêu cầu", code: 429, wait: time.Minute},
	} {
		for _, status := range []int{want.code, 200} {
			t.Run(fmt.Sprint(word, " ", status), func(t *testing.T) {
				server, a := newFakeTikTok(t)
				on("INIT", tiktoktest.Refusal(status, word))(server)
				p := newPost(t, a)
				result, err := p.publish()
				want.check(t, err)
				if len(p.handle) != 0 || result.Pending || result.Dead || len(result.Steps) != 1 || result.Steps[0].HTTPStatus != status || result.Steps[0].RawResponse != `{"code":"`+word+`","log_id":"20261225LOG"}` {
					t.Fatalf("%+v", result)
				}
			})
		}
	}
}

// The strict server refuses what the documentation forbids, and the adapter does not do it by itself.
func TestTikToksOwnLimits(t *testing.T) {
	server, a := newFakeTikTok(t)
	for range 5 {
		newPost(t, a).ask()
	}
	_, err := newPost(t, a).publish()
	wanted{text: "đã có 5 video chờ đăng trong app TikTok", code: 403, wait: time.Hour}.check(t, err)
	server.Work()
	server.PostAll(false)
	_, err = newPost(t, a).publish()
	wanted{text: "TikTok đang nhận quá nhiều yêu cầu", code: 429, wait: time.Minute}.check(t, err)
	server.Pass(time.Minute)
	newPost(t, a).ask()
}

// After these TikTok may have the video. Nobody can ask about it, so a person has to look.
func TestStartThatMayHaveWorked(t *testing.T) {
	for name, tc := range map[string]struct {
		fault  *fault
		videos int
		want   wanted
	}{
		"the answer is lost":                    {&fault{Done: true}, 1, wanted{text: silentText, retry: true, taken: true}},
		"the connection breaks before":          {&fault{}, 0, wanted{text: silentText, retry: true, taken: true}},
		"trouble after it was taken":            {&fault{Status: 500, Done: true, Body: tiktoktest.Refusal(500, "internal_error").Body}, 1, wanted{text: downText, code: 500, retry: true, taken: true}},
		"trouble with a word that is a refusal": {&fault{Status: 500, Done: true, Body: tiktoktest.Refusal(500, "invalid_param").Body}, 1, wanted{text: downText, code: 500, retry: true, taken: true}},
		"trouble, HTTP 200":                     {&fault{Status: 200, Done: true, Body: tiktoktest.Refusal(200, "internal_error").Body}, 1, wanted{text: unclearText, code: 500, retry: true, taken: true}},
		"trouble without a word":                {&fault{Status: 503, Done: true, Body: "<html>secret"}, 1, wanted{text: downText, code: 503, retry: true, taken: true}},
		"a word nobody knows":                   {&fault{Status: 403, Done: true, Body: tiktoktest.Refusal(403, "something_new").Body}, 1, wanted{text: unclearText, code: 403, retry: true, taken: true}},
		"no word":                               {&fault{Status: 404, Done: true}, 1, wanted{text: unclearText, code: 404, retry: true, taken: true}},
		"taken, without a name":                 {&fault{Status: 200, Done: true, Body: `{"data":{},"error":{"code":"ok"}}`}, 1, wanted{text: unclearText, code: 500, retry: true, taken: true}},
		"taken, with a strange name":            {&fault{Status: 200, Done: true, Body: `{"data":{"publish_id":"a\nb"},"error":{"code":"ok"}}`}, 1, wanted{text: unclearText, code: 500, retry: true, taken: true}},
	} {
		t.Run(name, func(t *testing.T) {
			server, a := newFakeTikTok(t)
			on("INIT", tc.fault)(server)
			p := newPost(t, a)
			result, err := p.publish()
			tc.want.check(t, err)
			if len(server.Videos()) != tc.videos || result.Pending || len(result.Steps) != 1 || len(p.handle) != 0 {
				t.Fatalf("%+v, %d videos", result, len(server.Videos()))
			}
		})
	}
}

func TestStartThatWasNeverMade(t *testing.T) {
	server, a := newFakeTikTok(t)
	server.Server.Close()
	result, err := newPost(t, a).publish()
	wanted{text: silentText, retry: true}.check(t, err)
	if len(result.Steps) != 1 {
		t.Fatalf("%+v", result)
	}
}

func TestHandleThatIsNotSaved(t *testing.T) {
	server, a := newFakeTikTok(t)
	p := newPost(t, a)
	p.noSave = errors.New("not saved")
	if result, err := p.publish(); !errors.Is(err, p.noSave) || result.Pending || len(result.Steps) != 1 || len(server.Videos()) != 1 {
		t.Fatalf("%+v, %v", result, err)
	}
}

// Nothing is sent for a post that cannot become a video.
func TestPostThatTikTokWouldNotTake(t *testing.T) {
	server, a := newFakeTikTok(t)
	for name, change := range map[string]func(*domain.Post){
		"another mode": func(p *domain.Post) {
			p.PlatformOptions = domain.PlatformOptions{domain.PlatformTikTok: json.RawMessage(`{"mode":"direct"}`)}
		},
		"a link":    func(p *domain.Post) { p.LinkURL = "https://a.example" },
		"no file":   func(p *domain.Post) { p.MediaURLs = nil },
		"two files": func(p *domain.Post) { p.MediaURLs = []string{"https://a.example/1", "https://a.example/2"} },
	} {
		p := newPost(t, a)
		change(p.post)
		result, err := p.publish()
		wanted{text: "bài thiếu thông tin TikTok cần"}.check(t, err)
		if len(result.Steps) != 0 {
			t.Errorf("%s: %+v", name, result)
		}
	}
	for _, lost := range []error{domain.ErrMediaNotFound, domain.ErrMediaChanged} {
		p := newPost(t, a)
		p.noFile = lost
		if result, err := p.publish(); !errors.Is(err, lost) || len(result.Steps) != 0 {
			t.Errorf("%+v, %v", result, err)
		}
	}
	p := newPost(t, a)
	p.noFile = errors.New("no database, https://secret.example")
	_, err := p.publish()
	wanted{text: "chưa đọc được tệp của bài", retry: true}.check(t, err)
	if calls := server.Calls(); len(calls) != 0 {
		t.Fatalf("calls %q", calls)
	}
}

func TestVideoThatTikTokGivesUp(t *testing.T) {
	for reason, want := range map[string]wanted{
		"video_pull_failed":                  {text: "TikTok không tải được video từ PostPilot", retry: true},
		"internal":                           {text: "TikTok gặp lỗi khi xử lý video", retry: true},
		"file_format_check_failed":           {text: "TikTok không nhận định dạng video"},
		"duration_check_failed":              {text: "TikTok không nhận độ dài video"},
		"frame_rate_check_failed":            {text: "TikTok không nhận tốc độ khung hình của video"},
		"picture_size_check_failed":          {text: "TikTok không nhận kích thước khung hình của video"},
		"auth_removed":                       {text: "tài khoản đã gỡ quyền của PostPilot"},
		"publish_cancelled":                  {text: "đã huỷ trong app TikTok"},
		"spam_risk":                          {text: "TikTok nghi bài là spam"},
		"spam_risk_text":                     {text: "TikTok nghi bài là spam"},
		"spam_risk_user_banned_from_posting": {text: "TikTok đang cấm tài khoản đăng bài"},
		"spam_risk_too_many_posts":           {text: "tài khoản đã đạt giới hạn đăng của TikTok hôm nay", wait: time.Hour},
		"something_new":                      {text: refusedVideo},
		"":                                   {text: refusedVideo},
		"secret http://127.0.0.1":            {text: refusedVideo},
	} {
		t.Run(reason, func(t *testing.T) {
			server, a := newFakeTikTok(t)
			p := newPost(t, a)
			p.ask()
			server.Fail(reason)
			result, err := p.publish()
			want.check(t, err)
			if !result.Dead || result.Pending || len(result.Steps) != 1 || !strings.Contains(result.Steps[0].RawResponse, `"status":"FAILED"`) {
				t.Fatalf("%+v", result)
			}
		})
	}
}

// A question starts nothing. It is asked again, unless TikTok does not know the video any more.
func TestQuestionThatIsNotAnswered(t *testing.T) {
	for name, tc := range map[string]struct {
		fault *fault
		want  wanted
	}{
		"access token":          {tiktoktest.Refusal(401, "access_token_invalid"), wanted{text: accessText, code: 401, token: true}},
		"permission":            {tiktoktest.Refusal(401, "scope_not_authorized"), wanted{text: noPermission, code: 401, retry: true}},
		"too many questions":    {tiktoktest.Refusal(429, "rate_limit_exceeded"), wanted{text: "TikTok đang nhận quá nhiều yêu cầu", code: 429, retry: true, wait: time.Minute}},
		"down":                  {tiktoktest.Refusal(500, "internal_error"), wanted{text: downText, code: 500, retry: true}},
		"a word nobody knows":   {tiktoktest.Refusal(400, "something_new"), wanted{text: unclearText, code: 400, retry: true}},
		"not readable":          {&fault{Status: 200, Body: `<html>`}, wanted{text: unclearText, code: 500, retry: true}},
		"no status":             {&fault{Status: 200, Body: `{"data":{},"error":{"code":"ok"}}`}, wanted{text: unclearText, code: 500, retry: true}},
		"no answer":             {&fault{}, wanted{text: silentText, retry: true}},
		"unknown video":         {tiktoktest.Refusal(400, "invalid_publish_id"), wanted{text: unclearText, code: 400, taken: true}},
		"unknown, HTTP 200":     {tiktoktest.Refusal(200, "invalid_publish_id"), wanted{text: unclearText, code: 500, taken: true}},
		"video of another user": {tiktoktest.Refusal(400, "token_not_authorized_for_specified_publish_id"), wanted{text: unclearText, code: 400, taken: true}},
	} {
		t.Run(name, func(t *testing.T) {
			server, a := newFakeTikTok(t)
			p := newPost(t, a)
			p.ask()
			on("STATUS", tc.fault)(server)
			result, err := p.publish()
			tc.want.check(t, err)
			if result.Dead || result.Pending || len(result.Steps) != 1 || result.Steps[0].Action != "TIKTOK_STATUS" {
				t.Fatalf("%+v", result)
			}
		})
	}
	_, a := newFakeTikTok(t)
	p := newPost(t, a)
	p.handle = domain.PublishHandle{"session": "of another platform"}
	if result, err := p.publish(); !errors.Is(err, domain.ErrOutcomeUnknown) || len(result.Steps) != 0 {
		t.Fatalf("%+v, %v", result, err)
	}
}

func TestStatusAnswers(t *testing.T) {
	const pending, handedOver, withoutID = "pending", "handed over", "without id"
	for answer, want := range map[string]string{
		`{"status":"PROCESSING_UPLOAD"}`:                                                             pending,
		`{"status":"PROCESSING_DOWNLOAD"}`:                                                           pending,
		`{"status":"SOMETHING_NEW"}`:                                                                 pending,
		`{"status":"secret http://127.0.0.1"}`:                                                       pending,
		`{"status":"SEND_TO_USER_INBOX"}`:                                                            handedOver,
		`{"status":"PUBLISH_COMPLETE"}`:                                                              withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":null}`:                           withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[]}`:                             withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[0]}`:                            withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[-7]}`:                           withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[7.4e18]}`:                       withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":["secret"]}`:                     withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":{"secret":1}}`:                   withoutID,
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[9223372036854775807]}`:          "9223372036854775807",
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":["7400000000000000001"]}`:        "7400000000000000001",
		`{"status":"PUBLISH_COMPLETE","publicaly_available_post_id":[7400000000000000001,7],"x":{}}`: "7400000000000000001",
	} {
		server, a := newFakeTikTok(t)
		p := newPost(t, a)
		p.ask()
		on("STATUS", &fault{Status: 200, Body: `{"data":` + answer + `,"error":{"code":"ok"}}`})(server)
		result := p.ask()
		got := result.ExternalPostID
		switch {
		case result.PublishedWithoutID:
			got += withoutID
		case result.HandedOver && result.Pending:
			got += handedOver
		case result.Pending:
			got += pending
		}
		if got != want || result.Dead {
			t.Errorf("%s: %q, want %q", answer, got, want)
		}
	}
}
