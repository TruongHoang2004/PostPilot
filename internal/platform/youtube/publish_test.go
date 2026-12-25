package youtube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/youtube/youtubetest"
)

func TestUploadInOneGo(t *testing.T) {
	y, a := newFakeYouTube(t)
	p := newPost(t, a, 5000)
	p.post.PlatformOptions = domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(`{"title":" Tiêu  đề\n","privacy":"private","made_for_kids":true,"synthetic_media":true}`)}
	result, err := p.publish(t.Context())
	if err != nil || !result.Pending || result.ExternalPostID != "" || result.Dead {
		t.Fatalf("%+v, %v", result, err)
	}
	if want := []string{"START", "SEND"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	if len(p.handle) != 1 || p.handle[keyVideo] != "video000001" || p.saved != 2 {
		t.Fatalf("handle %v after %d saves", p.handle, p.saved)
	}
	onlyVideo(t, y, p.file)
	type step struct {
		Action, Stage, Summary, Answer string
		Status                         int
	}
	var steps []step
	add := func(r *domain.PublishResult) {
		for _, s := range r.Steps {
			if s.Error != nil {
				t.Errorf("%s: %v", s.Action, s.Error)
			}
			steps = append(steps, step{s.Action, s.Stage, s.RequestSummary, s.RawResponse, s.HTTPStatus})
		}
	}
	add(result)

	// YouTube is still working, then it is done.
	if result, err = p.publish(t.Context()); err != nil || !result.Pending || result.ExternalPostID != "" {
		t.Fatalf("%+v, %v", result, err)
	}
	add(result)
	y.Process("processed", "")
	if result, err = p.publish(t.Context()); err != nil || result.Pending || result.ExternalPostID != "video000001" {
		t.Fatalf("%+v, %v", result, err)
	}
	add(result)
	if want := []step{
		{"YOUTUBE_START", "Mở phiên tải video", "title of 7 characters, private, 5000 bytes", `{}`, 200},
		{"YOUTUBE_SEND", "Tải video lên YouTube", "5000 bytes from 0", `{"of":5000,"received":5000}`, 201},
		{"YOUTUBE_STATUS", "Xử lý video", "", `{"reason":"","upload_status":"uploaded"}`, 200},
		{"YOUTUBE_STATUS", "Xử lý video", "", `{"reason":"","upload_status":"processed"}`, 200},
	}; !slices.Equal(steps, want) {
		t.Fatalf("steps\n%+v\nwant\n%+v", steps, want)
	}
	if got := a.PermalinkURL(domain.Channel{}, result.ExternalPostID); got != "https://www.youtube.com/watch?v=video000001" {
		t.Errorf("permalink %s", got)
	}
}

// What the author has said reaches YouTube as it was said: two of these are statements people are liable for.
func TestMetadata(t *testing.T) {
	for options, status := range map[string]map[string]any{
		`{"title":" Tiêu  đề\n","privacy":"private","made_for_kids":true,"synthetic_media":false}`: {"privacyStatus": "private", "selfDeclaredMadeForKids": true, "containsSyntheticMedia": false},
		`{"title":"Tiêu đề","privacy":"unlisted","made_for_kids":false,"synthetic_media":true}`:    {"privacyStatus": "unlisted", "selfDeclaredMadeForKids": false, "containsSyntheticMedia": true},
		`{"title":"Tiêu đề","privacy":"public","made_for_kids":false}`:                             {"privacyStatus": "public", "selfDeclaredMadeForKids": false, "containsSyntheticMedia": false},
	} {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.post.PlatformOptions = domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(options)}
		if _, err := p.publish(t.Context()); err != nil {
			t.Fatal(err)
		}
		want := map[string]map[string]any{"snippet": {"title": "Tiêu đề", "description": "Mô tả"}, "status": status}
		if got := onlyVideo(t, y, p.file).Metadata; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %#v", options, got)
		}
	}
}

// A post that no longer has what YouTube needs never leaves.
func TestStoredPostThatDoesNotFit(t *testing.T) {
	const complete = `{"title":"a","privacy":"public","made_for_kids":false}`
	for name, tc := range map[string]struct {
		options string
		files   int
	}{
		"kids not answered": {`{"title":"a","privacy":"public"}`, 1},
		"no visibility":     {`{"title":"a","made_for_kids":false}`, 1},
		"no title":          {`{"privacy":"public","made_for_kids":false}`, 1},
		"not readable":      {`[]`, 1},
		"no options":        {``, 1},
		"no file":           {complete, 0},
		"two files":         {complete, 2},
	} {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.post.PlatformOptions = domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(tc.options)}
		p.post.MediaURLs = slices.Repeat(p.post.MediaURLs, tc.files)
		result, err := p.publish(t.Context())
		if p.wantError(t, result, err, want{text: "bài thiếu thông tin YouTube cần"}); len(y.Calls()) != 0 {
			t.Errorf("%s: calls %q", name, y.Calls())
		}
	}
}

// Whatever breaks, the post becomes one video with the content of its file, and no second session is ever opened once
// a byte could have been sent.
func TestInterruptedUploads(t *testing.T) {
	once := func(call string, f fault) func(string, int) *fault {
		return func(c string, n int) *fault {
			if c == call && n == 1 {
				return &f
			}
			return nil
		}
	}
	for name, tc := range map[string]struct {
		fault func(string, int) *fault
		calls []string
	}{
		"cut before the first byte":    {once("SEND", fault{}), []string{"START", "SEND", "ASK", "SEND"}},
		"cut in the middle":            {once("SEND", fault{Keep: true, CutAt: 1234}), []string{"START", "SEND", "ASK", "SEND 1234-4999/5000"}},
		"cut before the answer":        {once("SEND", fault{Mute: true}), []string{"START", "SEND", "ASK"}},
		"server error":                 {once("SEND", fault{Status: 503}), []string{"START", "SEND", "ASK", "SEND"}},
		"server error, wait asked for": {once("SEND", fault{Status: 503, Header: map[string]string{"Retry-After": "7"}}), []string{"START", "SEND", "ASK", "SEND"}},
		"finished without a readable id": {func(c string, n int) *fault {
			if c == "SEND" {
				return &fault{Mute: true}
			}
			if n == 1 && c == "ASK" {
				return &fault{Status: 201, Body: `<html>`}
			}
			return nil
		}, []string{"START", "SEND", "ASK", "ASK"}},
		"eight times, a little further each time": {func(c string, n int) *fault {
			if c == "SEND" && n <= 8 {
				return &fault{Keep: true, CutAt: 100}
			}
			return nil
		}, []string{"START", "SEND", "ASK", "SEND 100-4999/5000", "ASK", "SEND 200-4999/5000", "ASK", "SEND 300-4999/5000", "ASK", "SEND 400-4999/5000", "ASK",
			"SEND 500-4999/5000", "ASK", "SEND 600-4999/5000", "ASK", "SEND 700-4999/5000", "ASK", "SEND 800-4999/5000"}},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			y.Break(tc.fault)
			p := newPost(t, a, 5000)
			result, err := p.publish(t.Context())
			if err != nil || !result.Pending {
				t.Fatalf("%+v, %v", result, err)
			}
			if !slices.Equal(y.Calls(), tc.calls) {
				t.Fatalf("calls %q, want %q", y.Calls(), tc.calls)
			}
			onlyVideo(t, y, p.file)
		})
	}
}

// YouTube says after each transfer how much it has. The next one goes on there, also when it is less than before.
func TestPartsOfAFile(t *testing.T) {
	y, a := newFakeYouTube(t)
	p := newPost(t, a, 5000)
	y.Break(func(c string, n int) *fault {
		switch {
		case c == "SEND" && n == 1:
			y.Receive(1, p.file[:50])
			return &fault{Status: 308, Header: map[string]string{"Range": "bytes=0-99"}}
		case c == "SEND" && n == 2:
			return &fault{Status: 308, Header: map[string]string{"Range": "bytes=0-49"}}
		}
		return nil
	})
	if result, err := p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	if want := []string{"START", "SEND", "SEND 100-4999/5000", "SEND 50-4999/5000"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	onlyVideo(t, y, p.file)
}

// The process ends in the middle: the next one goes on where YouTube is.
func TestUploadGoesOnAfterARestart(t *testing.T) {
	y, a := newFakeYouTube(t)
	ctx, stop := context.WithCancel(t.Context())
	y.Break(func(call string, n int) *fault {
		if call == "SEND" && n == 1 {
			return &fault{Keep: true, CutAt: 2000, Then: stop}
		}
		return nil
	})
	p := newPost(t, a, 5000)
	result, err := p.publish(ctx)
	if err == nil || result.Pending || result.Dead || errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Fatalf("%+v, %v", result, err)
	}
	if len(p.handle) != 2 || p.handle[keySession] == "" || p.handle[keyFile] != `size 5000 version "9b2cf535f27731c974343645a3985328"` {
		t.Fatalf("handle %v", p.handle)
	}
	if result, err = p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	if want := []string{"START", "SEND", "ASK", "SEND 2000-4999/5000"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	onlyVideo(t, y, p.file)
}

// A person who only wants to know gets an answer, and the video stays where it is.
func TestOnlyAsk(t *testing.T) {
	y, a := newFakeYouTube(t)
	ctx, stop := context.WithCancel(t.Context())
	y.Break(func(call string, n int) *fault {
		if call == "SEND" && n == 1 {
			return &fault{Keep: true, CutAt: 2000, Then: stop}
		}
		return nil
	})
	p := newPost(t, a, 5000)
	if _, err := p.publish(ctx); err == nil {
		t.Fatal("not interrupted")
	}
	p.onlyAsk = true
	result, err := p.publish(t.Context())
	p.wantError(t, result, err, want{text: "YouTube chưa nhận đủ video"})
	if want := []string{"START", "SEND", "ASK"}; !slices.Equal(y.Calls(), want) || p.handle[keySession] == "" || len(y.Videos()) != 0 {
		t.Fatalf("calls %q, handle %v", y.Calls(), p.handle)
	}
	y.Break(func(string, int) *fault { return &fault{} })
	result, err = p.publish(t.Context())
	p.wantError(t, result, err, want{text: "YouTube không trả lời", retry: true}) // nobody knows how much has arrived
	if want := []string{"START", "SEND", "ASK"}; !slices.Equal(slices.Compact(y.Calls()), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	y.Break(nil)
	session := p.handle[keySession]
	p.onlyAsk = false // the person wants it sent
	if result, err = p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	onlyVideo(t, y, p.file)

	p.handle, p.onlyAsk = domain.PublishHandle{keySession: session, keyFile: "size 5000 version v"}, true
	if result, err = p.publish(t.Context()); err != nil || !result.Pending || p.handle[keyVideo] != "video000001" { // all of it has arrived
		t.Fatalf("%+v, %v", result, err)
	}
}

// YouTube has the whole file and names the video later. Until then the post waits like one that is being processed.
func TestVideoIsNamedLater(t *testing.T) {
	y, a := newFakeYouTube(t)
	a.cfg.Pause = func(context.Context, time.Duration) error {
		t.Error("the worker waits")
		return nil
	}
	unnamed := &fault{Unnamed: true}
	y.Break(func(string, int) *fault { return unnamed })
	p := newPost(t, a, 5000)
	for _, p.onlyAsk = range []bool{false, false, true} {
		if result, err := p.publish(t.Context()); err != nil || !result.Pending || p.handle[keySession] == "" || p.handle[keyVideo] != "" {
			t.Fatalf("%+v, %v, handle %v", result, err, p.handle)
		}
	}
	unnamed = nil
	if result, err := p.publish(t.Context()); err != nil || !result.Pending || p.handle[keyVideo] != "video000001" {
		t.Fatalf("%+v, %v, handle %v", result, err, p.handle)
	}
	if want := []string{"START", "SEND", "ASK", "ASK", "ASK", "ASK"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	onlyVideo(t, y, p.file)
}

// The token expires while the last byte is on its way and the answer is lost: the session is asked again, with a new token
// and not with a second video.
func TestTokenExpiresAtTheEndOfAnUpload(t *testing.T) {
	y, a := newFakeYouTube(t)
	y.Break(func(call string, n int) *fault {
		switch {
		case call == "SEND":
			return &fault{Mute: true}
		case call == "ASK" && n == 1:
			return youtubetest.Refusal(401, "authError")
		}
		return nil
	})
	p := newPost(t, a, 5000)
	result, err := p.publish(t.Context())
	p.wantError(t, result, err, want{text: "YouTube từ chối quyền truy cập của Kênh", token: true})
	if p.handle[keySession] == "" {
		t.Fatalf("handle %v", p.handle)
	}
	if result, err = p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	if want := []string{"START", "SEND", "ASK", "ASK"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	onlyVideo(t, y, p.file)
}

func TestHandleThatIsNotSaved(t *testing.T) {
	t.Run("the session", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.noSave[1] = true
		if result, err := p.publish(t.Context()); !errors.Is(err, errNotSaved) || result.Pending {
			t.Fatalf("%+v, %v", result, err)
		}
		if want := []string{"START"}; !slices.Equal(y.Calls(), want) || len(y.Videos()) != 0 {
			t.Fatalf("calls %q", y.Calls())
		}
	})
	t.Run("the video", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.noSave[2] = true
		for range 2 { // the session answers with the video as often as it is asked
			if result, err := p.publish(t.Context()); err != nil || !result.Pending {
				t.Fatalf("%+v, %v", result, err)
			}
		}
		if want := []string{"START", "SEND", "ASK"}; !slices.Equal(y.Calls(), want) || p.handle[keyVideo] == "" {
			t.Fatalf("calls %q, handle %v", y.Calls(), p.handle)
		}
		onlyVideo(t, y, p.file)
	})
}

func TestPublicationThatCannotBeFound(t *testing.T) {
	y, a := newFakeYouTube(t)
	for name, handle := range map[string]domain.PublishHandle{
		"forgotten session": {keySession: y.URL + "/upload/youtube/v3/videos?upload_id=other", keyFile: "size 100 version v"},
		"foreign address":   {keySession: "https://evil.example/upload?upload_id=1", keyFile: "size 100 version v"},
		"no file":           {keySession: y.URL + "/upload/youtube/v3/videos?upload_id=other"},
		"no size":           {keySession: y.URL + "/upload/youtube/v3/videos?upload_id=other", keyFile: "size x version v"},
		"unknown key":       {"publish_id": "1"},
	} {
		p := newPost(t, a, 100)
		p.handle = handle
		if result, err := p.publish(t.Context()); !errors.Is(err, domain.ErrOutcomeUnknown) || result.Pending || result.Dead {
			t.Errorf("%s: %+v, %v", name, result, err)
		}
	}
	if want := []string{"ASK"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	y.Break(func(string, int) *fault { return &fault{Status: http.StatusGone} })
	p := newPost(t, a, 100)
	p.handle = domain.PublishHandle{keySession: y.URL + "/upload/youtube/v3/videos?upload_id=other", keyFile: "size 100 version v"}
	if _, err := p.publish(t.Context()); !errors.Is(err, domain.ErrOutcomeUnknown) {
		t.Errorf("410: %v", err)
	}
}

// The account has moved to another channel after the last look: the video is out there, and only a person can say what is
// to happen with it.
func TestVideoOnAnotherChannel(t *testing.T) {
	for channel, wrong := range map[string]bool{"": false, "UC123": false, "UC999": true, "moved": true} {
		y, a := newFakeYouTube(t)
		if y.Tell(channel); channel == "moved" {
			y, a = newFakeYouTube(t)
			y.Move(channel)
		}
		p := newPost(t, a, 100)
		for range 2 { // the session gives the same answer again
			result, err := p.publish(t.Context())
			if !wrong {
				if err != nil || !result.Pending || p.handle[keyVideo] == "" {
					t.Fatalf("%q: %+v, %v", channel, result, err)
				}
				break
			}
			p.wantError(t, result, err, want{text: "YouTube đưa video vào một kênh khác"})
			if !errors.Is(err, domain.ErrOutcomeUnknown) || strings.Contains(err.Error(), channel) || p.handle[keySession] == "" || p.handle[keyVideo] != "" {
				t.Fatalf("%q: %v, handle %v", channel, err, p.handle)
			}
		}
		onlyVideo(t, y, p.file)
	}
}

// want is what the worker reads from an error.
type want struct {
	text         string
	retry, token bool
	limit        domain.Limit
	dead         bool
}

func (p *post) wantError(t *testing.T, result *domain.PublishResult, err error, w want) {
	t.Helper()
	e, ok := asAPIError(err)
	if !ok {
		t.Fatalf("%T: %v", err, err)
	}
	if e.status >= 400 && e.ErrorCode() != e.status || e.status < 400 && e.ErrorCode() != 0 {
		t.Fatalf("%v: HTTP %d, code %d", err, e.status, e.ErrorCode())
	}
	if limit, limited := e.PublisherLimit(); e.OperatorText() != w.text || e.IsRetryable() != w.retry || e.IsTokenInvalid() != w.token || limit != w.limit ||
		limited != (w.limit.Wait > 0) || e.IsRateLimited() != limited || result.Dead != w.dead || result.Pending {
		t.Fatalf("%v: %q, retry %t, token %t, limit %+v, dead %t; want %+v", err, e.OperatorText(), e.IsRetryable(), e.IsTokenInvalid(), limit, result.Dead, w)
	}
}

func TestRefusedStart(t *testing.T) {
	noon := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC) // 12:00 in California
	platform := func(d time.Duration) domain.Limit { return domain.Limit{Scope: domain.LimitPlatform, Wait: d} }
	channel := func(d time.Duration) domain.Limit { return domain.Limit{Scope: domain.LimitChannel, Wait: d} }
	after := func(f *fault, seconds string) *fault {
		f.Header = map[string]string{"Retry-After": seconds}
		return f
	}
	for name, tc := range map[string]struct {
		fault *fault
		want  want
	}{
		"quota used up":            {youtubetest.Refusal(403, "quotaExceeded"), want{text: "PostPilot đã dùng hết lượt tải lên YouTube hôm nay", limit: platform(12*time.Hour + time.Minute)}},
		"daily limit":              {youtubetest.Refusal(403, "dailyLimitExceeded"), want{text: "PostPilot đã dùng hết lượt tải lên YouTube hôm nay", limit: platform(12*time.Hour + time.Minute)}},
		"channel limit":            {youtubetest.Refusal(400, "uploadLimitExceeded"), want{text: "kênh đã đạt giới hạn tải lên của YouTube", limit: channel(4 * time.Hour)}},
		"too fast":                 {youtubetest.Refusal(403, "rateLimitExceeded"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: platform(time.Minute)}},
		"too fast, long wait":      {after(youtubetest.Refusal(403, "rateLimitExceeded"), "86400"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: platform(10 * time.Minute)}},
		"too fast for a user":      {youtubetest.Refusal(403, "userRateLimitExceeded"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: channel(time.Minute)}},
		"too fast, date told":      {after(youtubetest.Refusal(403, "userRateLimitExceeded"), "Fri, 25 Dec 2026 20:05:00 GMT"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: channel(5 * time.Minute)}},
		"429":                      {&fault{Status: 429, Body: "slow down"}, want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: channel(time.Minute)}},
		"429, wait told":           {after(&fault{Status: 429}, "600"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: channel(10 * time.Minute)}},
		"title":                    {youtubetest.Refusal(400, "invalidTitle"), want{text: "YouTube không nhận tiêu đề"}},
		"description":              {youtubetest.Refusal(400, "invalidDescription"), want{text: "YouTube không nhận phần mô tả"}},
		"metadata":                 {youtubetest.Refusal(400, "invalidVideoMetadata"), want{text: "YouTube không nhận thông tin của video"}},
		"too large":                {youtubetest.Refusal(413, "uploadTooLarge"), want{text: "video quá lớn với YouTube"}},
		"no channel":               {youtubetest.Refusal(401, "youtubeSignupRequired"), want{text: "tài khoản Google này chưa có kênh YouTube"}},
		"forbidden":                {youtubetest.Refusal(403, "forbidden"), want{text: "Kênh thiếu quyền, cần kết nối lại YouTube"}},
		"permissions":              {youtubetest.Refusal(403, "insufficientPermissions"), want{text: "Kênh thiếu quyền, cần kết nối lại YouTube"}},
		"API off":                  {youtubetest.Refusal(403, "accessNotConfigured"), want{text: "ứng dụng Google của PostPilot chưa bật YouTube Data API"}},
		"unknown reason":           {youtubetest.Refusal(400, "somethingNew"), want{text: "YouTube từ chối video"}},
		"reason with an address":   {youtubetest.Refusal(400, "https://secret.example"), want{text: "YouTube từ chối video"}},
		"no JSON":                  {&fault{Status: 403, Body: "<html>secret</html>"}, want{text: "YouTube từ chối video"}},
		"token":                    {youtubetest.Refusal(401, "authError"), want{text: "YouTube từ chối quyền truy cập của Kênh", token: true}},
		"down":                     {youtubetest.Refusal(503, "backendError"), want{text: "YouTube đang lỗi", retry: true}},
		"down without words":       {&fault{Status: 502, Body: "<html>secret"}, want{text: "YouTube đang lỗi", retry: true}},
		"timeout":                  {&fault{Status: 408}, want{text: "YouTube đang lỗi", retry: true}},
		"redirect":                 {&fault{Status: 302, Header: map[string]string{"Location": "https://evil.example"}}, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"no address":               {&fault{Status: 200, Body: "{}"}, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"foreign address":          {&fault{Status: 200, Header: map[string]string{"Location": "https://evil.example/upload_id"}}, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"address without security": {&fault{Status: 200, Header: map[string]string{"Location": "http://www.googleapis.com/upload_id"}}, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"no answer":                {&fault{}, want{text: "YouTube không trả lời", retry: true}},
		"answer lost":              {&fault{Mute: true}, want{text: "YouTube không trả lời", retry: true}},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			a.now = func() time.Time { return noon }
			y.Break(func(string, int) *fault { return tc.fault })
			p := newPost(t, a, 100)
			result, err := p.publish(t.Context())
			p.wantError(t, result, err, tc.want)
			if want := []string{"START"}; !slices.Equal(y.Calls(), want) || p.saved != 0 || len(result.Steps) != 1 || !errors.Is(result.Steps[0].Error, err) || result.Steps[0].HTTPStatus != tc.fault.Status {
				t.Fatalf("calls %q, %d saves, steps %+v", y.Calls(), p.saved, result.Steps)
			}
		})
	}
}

func TestRefusedWhileSending(t *testing.T) {
	for name, tc := range map[string]struct {
		fault *fault
		calls int
		want  want
	}{
		"title":        {youtubetest.Refusal(400, "invalidTitle"), 2, want{text: "YouTube không nhận tiêu đề", dead: true}},
		"metadata":     {youtubetest.Refusal(400, "invalidVideoMetadata"), 2, want{text: "YouTube không nhận thông tin của video", dead: true}},
		"file name":    {youtubetest.Refusal(400, "invalidFilename"), 2, want{text: "YouTube từ chối video"}},
		"channel full": {youtubetest.Refusal(400, "uploadLimitExceeded"), 2, want{text: "kênh đã đạt giới hạn tải lên của YouTube", limit: domain.Limit{Scope: domain.LimitChannel, Wait: 4 * time.Hour}}},
		"permissions":  {youtubetest.Refusal(403, "insufficientPermissions"), 2, want{text: "Kênh thiếu quyền, cần kết nối lại YouTube"}},
		"no channel":   {youtubetest.Refusal(401, "youtubeSignupRequired"), 2, want{text: "tài khoản Google này chưa có kênh YouTube"}},
		"API off":      {youtubetest.Refusal(403, "accessNotConfigured"), 2, want{text: "ứng dụng Google của PostPilot chưa bật YouTube Data API"}},
		"description":  {youtubetest.Refusal(400, "invalidDescription"), 2, want{text: "YouTube không nhận phần mô tả", dead: true}},
		"unknown word": {youtubetest.Refusal(400, "badRequest"), 2, want{text: "YouTube từ chối video"}},
		"no word":      {&fault{Status: 400}, 2, want{text: "YouTube từ chối video"}},
		"forbidden":    {youtubetest.Refusal(403, "forbidden"), 2, want{text: "Kênh thiếu quyền, cần kết nối lại YouTube"}},
		"quota":        {youtubetest.Refusal(403, "quotaExceeded"), 2, want{text: "PostPilot đã dùng hết lượt tải lên YouTube hôm nay", limit: domain.Limit{Scope: domain.LimitPlatform, Wait: 12*time.Hour + time.Minute}}},
		"429":          {&fault{Status: 429}, 2, want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: domain.Limit{Scope: domain.LimitChannel, Wait: time.Minute}}},
		"too large":    {youtubetest.Refusal(413, "uploadTooLarge"), 2, want{text: "video quá lớn với YouTube", dead: true}},
		"token":        {youtubetest.Refusal(401, "authError"), 2, want{text: "YouTube từ chối quyền truy cập của Kênh", token: true}},
		"down":         {youtubetest.Refusal(503, "backendError"), 6, want{text: "YouTube đang lỗi", retry: true}},
		"no answer":    {&fault{}, 6, want{text: "YouTube không trả lời", retry: true}},
		"long wait":    {&fault{Status: 503, Header: map[string]string{"Retry-After": "61"}}, 2, want{text: "YouTube đang lỗi", retry: true}},
		"wrong range":  {&fault{Status: 308, Header: map[string]string{"Range": "bytes=5-9"}}, 6, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"beyond":       {&fault{Status: 308, Header: map[string]string{"Range": "bytes=0-100"}}, 6, want{text: "YouTube không trả lời rõ ràng", retry: true}},
		"no id":        {&fault{Status: 200, Body: `{"id":"a b"}`}, 6, want{text: "YouTube không trả lời rõ ràng", retry: true}},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			a.now = func() time.Time { return time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC) } // 12:00 in California
			y.Break(func(call string, _ int) *fault {
				if call == "START" {
					return nil
				}
				return tc.fault
			})
			p := newPost(t, a, 100)
			result, err := p.publish(t.Context())
			p.wantError(t, result, err, tc.want)
			if len(y.Calls()) != tc.calls || p.handle[keySession] == "" {
				t.Fatalf("calls %q, handle %v", y.Calls(), p.handle)
			}
		})
	}
}

func TestPauses(t *testing.T) {
	y, a := newFakeYouTube(t)
	var pauses []time.Duration
	a.cfg.Pause = func(_ context.Context, d time.Duration) error {
		pauses = append(pauses, d)
		return nil
	}
	y.Break(func(call string, n int) *fault {
		switch {
		case call == "ASK" && n == 2:
			return &fault{Status: 503, Header: map[string]string{"Retry-After": "30"}}
		case call != "START":
			return &fault{Status: 503}
		}
		return nil
	})
	p := newPost(t, a, 100)
	if _, err := p.publish(t.Context()); err == nil {
		t.Fatal("no error")
	}
	if want := []time.Duration{time.Second, 2 * time.Second, 30 * time.Second, 8 * time.Second}; !slices.Equal(pauses, want) {
		t.Fatalf("pauses %v", pauses)
	}
}

// An attempt has an end, even when each transfer brings something.
func TestEndlessTransfers(t *testing.T) {
	y, a := newFakeYouTube(t)
	y.Break(func(call string, n int) *fault {
		if call != "SEND" {
			return nil
		}
		return &fault{Status: 308, Header: map[string]string{"Range": fmt.Sprintf("bytes=0-%d", n)}}
	})
	p := newPost(t, a, 1000)
	result, err := p.publish(t.Context())
	p.wantError(t, result, err, want{text: "YouTube không trả lời", retry: true})
	if n := len(y.Calls()); n != 201 || p.handle[keySession] == "" {
		t.Fatalf("%d calls, handle %v", n, p.handle)
	}
}

// Every call has a time limit of its own.
func TestNoAnswerInTime(t *testing.T) {
	for _, call := range []string{"START", "ASK", "STATUS", "CHANNEL", "TOKEN"} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			y, a := newFakeYouTube(t)
			a.reply = 500 * time.Millisecond // the call has to reach YouTube within it, also on a busy machine
			y.Break(func(c string, _ int) *fault {
				if c == call {
					return &fault{Mute: true, Hang: true}
				}
				return nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			p := newPost(t, a, 100)
			var err error
			switch call {
			case "START":
			case "ASK":
				p.handle = domain.PublishHandle{keySession: y.URL + "/upload/youtube/v3/videos?upload_id=1", keyFile: "size 100 version v"}
			case "STATUS":
				p.handle = domain.PublishHandle{keyVideo: "video000009"}
			case "CHANNEL":
				_, err = a.VerifyToken(ctx, accessToken)
			case "TOKEN":
				_, err = a.Refresh(ctx, app, youtubetest.RefreshToken)
			}
			if call != "CHANNEL" && call != "TOKEN" {
				var result *domain.PublishResult
				result, err = p.publish(ctx)
				p.wantError(t, result, err, want{text: "YouTube không trả lời", retry: true})
			}
			if err == nil || ctx.Err() != nil || !slices.Contains(y.Calls(), call) {
				t.Fatalf("%v after %q", err, y.Calls())
			}
		})
	}
}

func TestPause(t *testing.T) {
	started := time.Now()
	if err := pause(t.Context(), 30*time.Millisecond); err != nil || time.Since(started) < 30*time.Millisecond {
		t.Fatalf("%v after %v", err, time.Since(started))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := pause(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// The storage stands still or breaks off while YouTube waits for the file: the transfer ends, goes on from there, and
// nobody blames YouTube.
func TestStorageThatDoesNotDeliver(t *testing.T) {
	const noFile = "chưa đọc được tệp của bài"
	for name, tc := range map[string]struct {
		end    error
		detail string
	}{
		"stands still": {nil, "youtube: read the file: nothing more came"},
		"breaks off":   {io.ErrUnexpectedEOF, "youtube: read the file: it broke off"},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			stallOnce(a, func() { y.Settle(1) })
			p := newPost(t, a, 5000)
			opened := 0
			p.body = func(rest []byte) io.ReadCloser {
				if opened++; opened == 1 {
					return deliver(tc.end, 0, rest[:2000])
				}
				return io.NopCloser(bytes.NewReader(rest))
			}
			result, err := p.publish(t.Context())
			if err != nil || !result.Pending || opened != 2 {
				t.Fatalf("%+v, %v, opened %d times", result, err, opened)
			}
			if broken := result.Steps[1]; broken.Action != "YOUTUBE_SEND" || broken.Error == nil || broken.Error.Error() != tc.detail || broken.HTTPStatus != 0 {
				t.Fatalf("%+v", broken)
			}
			onlyVideo(t, y, p.file)

			_, a = newFakeYouTube(t)
			a.stall = 100 * time.Millisecond
			p = newPost(t, a, 5000)
			p.body = func([]byte) io.ReadCloser { return deliver(tc.end, 0) }
			result, err = p.publish(t.Context())
			p.wantError(t, result, err, want{text: noFile, retry: true})
			if p.handle[keySession] == "" {
				t.Fatal("the session is lost")
			}
		})
	}
	t.Run("the run is cut", func(t *testing.T) {
		_, a := newFakeYouTube(t)
		ctx, stop := context.WithCancel(t.Context())
		p := newPost(t, a, 5000)
		p.body = func([]byte) io.ReadCloser { return ending(stop) }
		if result, err := p.publish(ctx); err == nil || len(result.Steps) < 2 || result.Steps[1].Error.Error() != "youtube: send the video: the call was cut" {
			t.Fatalf("%+v, %v", result.Steps, err)
		}
	})
}

func TestFileThatCannotBeUsed(t *testing.T) {
	const noFile = "chưa đọc được tệp của bài"
	t.Run("too large", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		a.cfg.MaxVideoBytes = 3 << 20
		p := newPost(t, a, 3<<20+1)
		result, err := p.publish(t.Context())
		p.wantError(t, result, err, want{text: "video lớn hơn 3 MB"})
		if len(y.Calls()) != 0 {
			t.Fatalf("calls %q", y.Calls())
		}
	})
	t.Run("storage down at the start", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.openFail = func(int64) error { return errors.New("down") }
		result, err := p.publish(t.Context())
		p.wantError(t, result, err, want{text: noFile, retry: true})
		if len(y.Calls()) != 0 {
			t.Fatalf("calls %q", y.Calls())
		}
	})
	t.Run("storage down for a moment", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 5000)
		y.Break(func(call string, n int) *fault {
			if call == "SEND" && n == 1 {
				return &fault{Keep: true, CutAt: 10}
			}
			return nil
		})
		failures := 2
		p.openFail = func(offset int64) error {
			if failures--; offset > 0 && failures >= 0 {
				return errors.New("down")
			}
			return nil
		}
		if result, err := p.publish(t.Context()); err != nil || !result.Pending {
			t.Fatalf("%+v, %v", result, err)
		}
		onlyVideo(t, y, p.file)
	})
	for name, gone := range map[string]error{"gone": domain.ErrMediaNotFound, "changed": domain.ErrMediaChanged} {
		t.Run(name+" at the start", func(t *testing.T) {
			y, a := newFakeYouTube(t)
			p := newPost(t, a, 100)
			p.openFail = func(int64) error { return gone }
			if result, err := p.publish(t.Context()); !errors.Is(err, gone) || result.Dead || len(y.Calls()) != 0 {
				t.Fatalf("%+v, %v, calls %q", result, err, y.Calls())
			}
		})
		t.Run(name+" in the middle", func(t *testing.T) {
			y, a := newFakeYouTube(t)
			p := newPost(t, a, 100)
			y.Break(func(call string, n int) *fault {
				if call == "SEND" {
					return &fault{Keep: true, CutAt: 10}
				}
				return nil
			})
			p.openFail = func(offset int64) error {
				if offset > 0 {
					return gone
				}
				return nil
			}
			if result, err := p.publish(t.Context()); !errors.Is(err, gone) || !result.Dead {
				t.Fatalf("%+v, %v, calls %q", result, err, y.Calls())
			}
		})
	}
	t.Run("another file in the middle", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		y.Break(func(call string, n int) *fault {
			if call == "SEND" {
				p.version = `"another"`
				return &fault{Keep: true, CutAt: 10}
			}
			return nil
		})
		result, err := p.publish(t.Context())
		p.wantError(t, result, err, want{text: "tệp của bài bị thay trong lúc tải lên", dead: true})
		if want := []string{"START", "SEND", "ASK"}; !slices.Equal(y.Calls(), want) {
			t.Fatalf("calls %q", y.Calls())
		}
	})
	t.Run("another file, but all of it has arrived", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.noSave[2] = true
		if _, err := p.publish(t.Context()); err != nil {
			t.Fatal(err)
		}
		p.version, p.openFail = `"another"`, func(int64) error { return domain.ErrMediaNotFound }
		if result, err := p.publish(t.Context()); err != nil || !result.Pending || p.handle[keyVideo] == "" {
			t.Fatalf("%+v, %v", result, err)
		}
		onlyVideo(t, y, p.file)
	})
}

// A transfer in which something moves is not cut, however long it takes.
func TestSlowTransfer(t *testing.T) {
	y, a := newFakeYouTube(t)
	a.stall = 500 * time.Millisecond // all of it takes longer
	p := newPost(t, a, 1000)
	p.body = func(rest []byte) io.ReadCloser {
		return deliver(io.EOF, 60*time.Millisecond, slices.Collect(slices.Chunk(rest, 100))...)
	}
	if result, err := p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	if want := []string{"START", "SEND"}; !slices.Equal(y.Calls(), want) {
		t.Fatalf("calls %q", y.Calls())
	}
	onlyVideo(t, y, p.file)
}

// A transfer in which nothing moves is cut.
func TestStalledTransfer(t *testing.T) {
	y, a := newFakeYouTube(t)
	stallOnce(a, func() {})
	release := make(chan struct{})
	var hung atomic.Bool
	inner := y.Config.Handler
	y.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && !strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") && hung.CompareAndSwap(false, true) {
			buffer := make([]byte, 10)
			_, _ = r.Body.Read(buffer)
			<-release
			return
		}
		inner.ServeHTTP(w, r)
	})
	defer close(release)
	p := newPost(t, a, 8<<20)
	started := time.Now()
	result, err := p.publish(t.Context())
	if err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
	}
	if got := result.Steps[1].Error; got == nil || got.Error() != "youtube: send the video: the call was cut" { // not about the file
		t.Fatalf("%v", got)
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("took %v", took)
	}
	onlyVideo(t, y, p.file)
}

func TestStatus(t *testing.T) {
	status := func(upload, failure, rejection string) map[string]string {
		return map[string]string{"uploadStatus": upload, "failureReason": failure, "rejectionReason": rejection}
	}
	for name, tc := range map[string]struct {
		status map[string]string // nil: not listed
		text   string            // empty: still pending
	}{
		"not listed":   {nil, ""},
		"working":      {status("uploaded", "", ""), ""},
		"unknown word": {status("somethingNew", "", ""), ""},
		"no word":      {status("https://secret.example/upload_id", "", ""), ""},
		"nothing told": {status("", "", ""), ""},
		"codec":        {status("failed", "codec", ""), "YouTube không đọc được định dạng video"},
		"failed":       {status("failed", "", ""), "YouTube không xử lý được video"},
		"failed, new":  {status("failed", "brandNew", ""), "YouTube không xử lý được video"},
		"conversion":   {status("failed", "conversion", ""), "YouTube không chuyển đổi được video"},
		"empty":        {status("failed", "emptyFile", ""), "tệp video rỗng"},
		"no video":     {status("failed", "invalidFile", ""), "YouTube không đọc được tệp này"},
		"too small":    {status("failed", "tooSmall", ""), "tệp video quá nhỏ"},
		"aborted":      {status("failed", "uploadAborted", ""), "lượt tải lên YouTube bị ngắt"},
		"claim":        {status("rejected", "", "claim"), "YouTube từ chối vì bản quyền"},
		"copyright":    {status("rejected", "", "copyright"), "YouTube từ chối vì bản quyền"},
		"content":      {status("rejected", "", "inappropriate"), "YouTube từ chối vì nội dung không phù hợp"},
		"legal":        {status("rejected", "", "legal"), "YouTube từ chối vì lý do pháp lý"},
		"too long":     {status("rejected", "", "length"), "video quá dài với kênh này"},
		"terms":        {status("rejected", "", "termsOfUse"), "YouTube từ chối vì vi phạm điều khoản"},
		"trademark":    {status("rejected", "", "trademark"), "YouTube từ chối vì vi phạm nhãn hiệu"},
		"closed":       {status("rejected", "", "uploaderAccountClosed"), "tài khoản YouTube đã đóng"},
		"suspended":    {status("rejected", "", "uploaderAccountSuspended"), "tài khoản YouTube đang bị khoá"},
		"duplicate":    {status("rejected", "", "duplicate"), "YouTube từ chối vì trùng một video đã có"},
		"rejected":     {status("rejected", "", "https://secret"), "YouTube từ chối video"},
		"deleted":      {status("deleted", "", ""), "video đã bị xoá trên YouTube"},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			if tc.status != nil {
				y.Put(youtubetest.Video{ID: "video000009", Status: tc.status})
			}
			p := newPost(t, a, 100)
			p.handle = domain.PublishHandle{keyVideo: "video000009"}
			result, err := p.publish(t.Context())
			if tc.text == "" {
				if err != nil || !result.Pending || result.Dead || result.ExternalPostID != "" {
					t.Fatalf("%+v, %v", result, err)
				}
				return
			}
			p.wantError(t, result, err, want{text: tc.text, dead: true})
		})
	}
	t.Run("not answered", func(t *testing.T) {
		y, a := newFakeYouTube(t)
		p := newPost(t, a, 100)
		p.handle = domain.PublishHandle{keyVideo: "video000009"}
		for _, tc := range []struct {
			fault *fault
			want  want
		}{
			{youtubetest.Refusal(503, "backendError"), want{text: "YouTube đang lỗi", retry: true}},
			{youtubetest.Refusal(401, "authError"), want{text: "YouTube từ chối quyền truy cập của Kênh", token: true}},
			{youtubetest.Refusal(403, "rateLimitExceeded"), want{text: "YouTube đang nhận quá nhiều yêu cầu", limit: domain.Limit{Scope: domain.LimitPlatform, Wait: time.Minute}}},
			{&fault{Status: 200, Body: "<html>"}, want{text: "YouTube không trả lời rõ ràng", retry: true}},
			{&fault{}, want{text: "YouTube không trả lời", retry: true}},
		} {
			y.Break(func(string, int) *fault { return tc.fault })
			result, err := p.publish(t.Context())
			p.wantError(t, result, err, tc.want)
		}
		if p.saved != 0 {
			t.Fatalf("%d saves", p.saved)
		}
	})
}

// The log of an attempt keeps the words YouTube has for what went wrong, and nothing else of an answer.
func TestWordsInTheLog(t *testing.T) {
	y, a := newFakeYouTube(t)
	logged := func(p *post) string {
		result, _ := p.publish(t.Context())
		return result.Steps[len(result.Steps)-1].RawResponse
	}
	asked := newPost(t, a, 100)
	asked.handle = domain.PublishHandle{keyVideo: "video000009"}
	if got := logged(asked); got != `{"found":false}` {
		t.Errorf("not listed: %s", got)
	}
	y.Put(youtubetest.Video{ID: "video000009", Status: map[string]string{"uploadStatus": "rejected", "rejectionReason": "copyright"}})
	if got := logged(asked); got != `{"reason":"copyright","upload_status":"rejected"}` {
		t.Errorf("rejected: %s", got)
	}
	for reason, want := range map[string]string{"invalidTitle": `{"reason":"invalidTitle"}`, "https://secret.example": `{}`} {
		y.Break(func(string, int) *fault { return youtubetest.Refusal(400, reason) })
		if got := logged(newPost(t, a, 100)); got != want {
			t.Errorf("%s: %s", reason, got)
		}
	}
}

// YouTube shows the videos of a project it has not verified to nobody but their owner. The post is out all the same.
func TestVisibilityYouTubeHasChosen(t *testing.T) {
	for shown, remark := range map[string]string{
		"private":  "", // as the author wanted
		"unlisted": "YouTube đang để video ở chế độ Ai có link",
		"public":   "YouTube đang để video ở chế độ Công khai",
		"":         "",
		"new word": "",
	} {
		chosen(t, "private", shown, remark)
	}
	chosen(t, "unlisted", "private", "YouTube đang để video ở chế độ Riêng tư")
}

func chosen(t *testing.T, wanted, shown, remark string) {
	t.Helper()
	y, a := newFakeYouTube(t)
	y.Put(youtubetest.Video{ID: "video000009", Status: map[string]string{"uploadStatus": "processed", "privacyStatus": shown}})
	p := newPost(t, a, 100)
	p.post.PlatformOptions = domain.PlatformOptions{domain.PlatformYouTube: json.RawMessage(`{"title":"a","privacy":"` + wanted + `","made_for_kids":false}`)}
	p.handle = domain.PublishHandle{keyVideo: "video000009"}
	result, err := p.publish(t.Context())
	if err != nil || result.ExternalPostID != "video000009" || result.Remark != remark || strings.Contains(result.Steps[0].RawResponse, `"privacy"`) != (remark != "") {
		t.Errorf("wanted %s, shown %q: %+v, %v", wanted, shown, result, err)
	}
}

// Random faults in random places, with the handles of the worker: never two videos, never a video with other content.
func TestOnePostAtMostOneVideo(t *testing.T) {
	finished := 0
	for seed := range int64(300) {
		random, network := rand.New(rand.NewSource(seed)), rand.New(rand.NewSource(seed+1000))
		y, a := newFakeYouTube(t)
		y.Break(func(call string, _ int) *fault {
			switch network.Intn(8) {
			case 0:
				return &fault{}
			case 1:
				return &fault{Mute: true}
			case 2:
				return &fault{Status: []int{408, 429, 500, 502, 503, 504}[network.Intn(6)]}
			case 3:
				if call == "SEND" {
					return &fault{Keep: true, CutAt: network.Intn(700)}
				}
			case 4:
				return &fault{Status: 201, Body: `{"id":""}`}
			case 5:
				return &fault{Unnamed: true}
			}
			return nil
		})
		p := newPost(t, a, 1000)
		for n := range 40 {
			p.noSave = map[int]bool{p.saved + 1: random.Intn(4) == 0, p.saved + 2: random.Intn(4) == 0}
			ctx, stop := context.WithCancel(t.Context())
			steps := random.Intn(6)
			a.cfg.Pause = func(ctx context.Context, _ time.Duration) error { // the process ends at some point
				if steps--; steps < 0 {
					stop()
				}
				return ctx.Err()
			}
			result, err := p.publish(ctx)
			stop()
			y.Process("processed", "")
			if result.ExternalPostID != "" {
				onlyVideo(t, y, p.file)
				finished++
				break
			}
			if errors.Is(err, domain.ErrOutcomeUnknown) || result.Dead || len(y.Videos()) > 1 {
				t.Fatalf("seed %d, call %d: %+v, %v; %d videos after %q", seed, n, result, err, len(y.Videos()), y.Calls())
			}
		}
	}
	if finished < 290 {
		t.Fatalf("only %d of 300 posts were published", finished)
	}
}
