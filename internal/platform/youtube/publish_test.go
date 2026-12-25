package youtube

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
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
	video := onlyVideo(t, y, p.file)
	want := map[string]map[string]any{
		"snippet": {"title": "Tiêu đề", "description": "Mô tả"},
		"status":  {"privacyStatus": "private", "selfDeclaredMadeForKids": true, "containsSyntheticMedia": true},
	}
	if fmt.Sprint(video.Metadata) != fmt.Sprint(want) {
		t.Fatalf("metadata %v, want %v", video.Metadata, want)
	}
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
		"part taken": {once("SEND", fault{Status: 308, Header: map[string]string{"Range": "bytes=0-99"}}), []string{"START", "SEND", "SEND 100-4999/5000"}},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			y.Break(tc.fault)
			if name == "part taken" {
				y.Break(func(c string, n int) *fault {
					if c == "SEND" && n == 1 {
						y.Receive(1, newPost(t, a, 5000).file[:100])
						return &fault{Status: 308, Header: map[string]string{"Range": "bytes=0-99"}}
					}
					return nil
				})
			}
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

// The process ends in the middle: the next one goes on where YouTube is.
func TestUploadGoesOnAfterARestart(t *testing.T) {
	y, a := newFakeYouTube(t)
	ctx, stop := context.WithCancel(t.Context())
	y.Break(func(call string, n int) *fault {
		if call == "SEND" && n == 1 {
			stop()
			return &fault{Keep: true, CutAt: 2000}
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
	p.wantError(t, result, err, want{text: textAccess, token: true})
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
	for channel, wrong := range map[string]bool{"": false, "UC123": false, "UC999": true} {
		y, a := newFakeYouTube(t)
		y.Tell(channel)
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
	if code := e.ErrorCode(); code != 0 && code < 400 {
		t.Fatalf("%v: code %d is no error", err, code)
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
		"quota used up":            {youtubetest.Refusal(403, "quotaExceeded"), want{text: textQuotaUsed, limit: platform(12*time.Hour + time.Minute)}},
		"daily limit":              {youtubetest.Refusal(403, "dailyLimitExceeded"), want{text: textQuotaUsed, limit: platform(12*time.Hour + time.Minute)}},
		"channel limit":            {youtubetest.Refusal(400, "uploadLimitExceeded"), want{text: textChannelFull, limit: channel(4 * time.Hour)}},
		"too fast":                 {youtubetest.Refusal(403, "rateLimitExceeded"), want{text: textBusy, limit: platform(time.Minute)}},
		"too fast, long wait":      {after(youtubetest.Refusal(403, "rateLimitExceeded"), "86400"), want{text: textBusy, limit: platform(10 * time.Minute)}},
		"too fast for a user":      {youtubetest.Refusal(403, "userRateLimitExceeded"), want{text: textBusy, limit: channel(time.Minute)}},
		"429":                      {&fault{Status: 429, Body: "slow down"}, want{text: textBusy, limit: channel(time.Minute)}},
		"429, wait told":           {after(&fault{Status: 429}, "600"), want{text: textBusy, limit: channel(10 * time.Minute)}},
		"title":                    {youtubetest.Refusal(400, "invalidTitle"), want{text: "YouTube không nhận tiêu đề"}},
		"description":              {youtubetest.Refusal(400, "invalidDescription"), want{text: "YouTube không nhận phần mô tả"}},
		"too large":                {youtubetest.Refusal(413, "uploadTooLarge"), want{text: "video quá lớn với YouTube"}},
		"no channel":               {youtubetest.Refusal(401, "youtubeSignupRequired"), want{text: "tài khoản Google này chưa có kênh YouTube"}},
		"forbidden":                {youtubetest.Refusal(403, "forbidden"), want{text: textPermissions}},
		"permissions":              {youtubetest.Refusal(403, "insufficientPermissions"), want{text: textPermissions}},
		"API off":                  {youtubetest.Refusal(403, "accessNotConfigured"), want{text: "ứng dụng Google của PostPilot chưa bật YouTube Data API"}},
		"unknown reason":           {youtubetest.Refusal(400, "somethingNew"), want{text: textRefused}},
		"reason with an address":   {youtubetest.Refusal(400, "https://secret.example"), want{text: textRefused}},
		"no JSON":                  {&fault{Status: 403, Body: "<html>secret</html>"}, want{text: textRefused}},
		"token":                    {youtubetest.Refusal(401, "authError"), want{text: textAccess, token: true}},
		"down":                     {youtubetest.Refusal(503, "backendError"), want{text: textDown, retry: true}},
		"down without words":       {&fault{Status: 502, Body: "<html>secret"}, want{text: textDown, retry: true}},
		"timeout":                  {&fault{Status: 408}, want{text: textDown, retry: true}},
		"redirect":                 {&fault{Status: 302, Header: map[string]string{"Location": "https://evil.example"}}, want{text: textUnclear, retry: true}},
		"no address":               {&fault{Status: 200, Body: "{}"}, want{text: textUnclear, retry: true}},
		"foreign address":          {&fault{Status: 200, Header: map[string]string{"Location": "https://evil.example/upload_id"}}, want{text: textUnclear, retry: true}},
		"address without security": {&fault{Status: 200, Header: map[string]string{"Location": "http://www.googleapis.com/upload_id"}}, want{text: textUnclear, retry: true}},
		"no answer":                {&fault{}, want{text: textNoAnswer, retry: true}},
		"answer lost":              {&fault{Mute: true}, want{text: textNoAnswer, retry: true}},
	} {
		t.Run(name, func(t *testing.T) {
			y, a := newFakeYouTube(t)
			a.now = func() time.Time { return noon }
			y.Break(func(string, int) *fault { return tc.fault })
			p := newPost(t, a, 100)
			result, err := p.publish(t.Context())
			p.wantError(t, result, err, tc.want)
			if want := []string{"START"}; !slices.Equal(y.Calls(), want) || p.saved != 0 || len(result.Steps) != 1 || !errors.Is(result.Steps[0].Error, err) {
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
		"description":  {youtubetest.Refusal(400, "invalidDescription"), 2, want{text: "YouTube không nhận phần mô tả", dead: true}},
		"unknown word": {youtubetest.Refusal(400, "badRequest"), 2, want{text: textRefused}},
		"no word":      {&fault{Status: 400}, 2, want{text: textRefused}},
		"forbidden":    {youtubetest.Refusal(403, "forbidden"), 2, want{text: textPermissions}},
		"quota":        {youtubetest.Refusal(403, "quotaExceeded"), 2, want{text: textQuotaUsed, limit: domain.Limit{Scope: domain.LimitPlatform, Wait: 12*time.Hour + time.Minute}}},
		"429":          {&fault{Status: 429}, 2, want{text: textBusy, limit: domain.Limit{Scope: domain.LimitChannel, Wait: time.Minute}}},
		"too large":    {youtubetest.Refusal(413, "uploadTooLarge"), 2, want{text: "video quá lớn với YouTube", dead: true}},
		"token":        {youtubetest.Refusal(401, "authError"), 2, want{text: textAccess, token: true}},
		"down":         {youtubetest.Refusal(503, "backendError"), 6, want{text: textDown, retry: true}},
		"no answer":    {&fault{}, 6, want{text: textNoAnswer, retry: true}},
		"long wait":    {&fault{Status: 503, Header: map[string]string{"Retry-After": "61"}}, 2, want{text: textDown, retry: true}},
		"wrong range":  {&fault{Status: 308, Header: map[string]string{"Range": "bytes=5-9"}}, 6, want{text: textUnclear, retry: true}},
		"beyond":       {&fault{Status: 308, Header: map[string]string{"Range": "bytes=0-100"}}, 6, want{text: textUnclear, retry: true}},
		"no id":        {&fault{Status: 200, Body: `{"id":"a b"}`}, 6, want{text: textUnclear, retry: true}},
		"never ending": {&fault{Status: 308, Header: map[string]string{"Range": "bytes=0-99"}}, 7, want{text: textUnclear, retry: true}},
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

// A transfer in which nothing moves is cut; one that moves slowly is not.
func TestStalledTransfer(t *testing.T) {
	y, a := newFakeYouTube(t)
	a.stall = 100 * time.Millisecond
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
	if result, err := p.publish(t.Context()); err != nil || !result.Pending {
		t.Fatalf("%+v, %v", result, err)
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
		"nothing told": {status("", "", ""), ""},
		"codec":        {status("failed", "codec", ""), "YouTube không đọc được định dạng video"},
		"failed":       {status("failed", "", ""), "YouTube không xử lý được video"},
		"failed, new":  {status("failed", "brandNew", ""), "YouTube không xử lý được video"},
		"copyright":    {status("rejected", "", "copyright"), "YouTube từ chối vì bản quyền"},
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
			{youtubetest.Refusal(503, "backendError"), want{text: textDown, retry: true}},
			{youtubetest.Refusal(401, "authError"), want{text: textAccess, token: true}},
			{youtubetest.Refusal(403, "rateLimitExceeded"), want{text: textBusy, limit: domain.Limit{Scope: domain.LimitPlatform, Wait: time.Minute}}},
			{&fault{Status: 200, Body: "<html>"}, want{text: textUnclear, retry: true}},
			{&fault{}, want{text: textNoAnswer, retry: true}},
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

// YouTube shows the videos of a project it has not verified to nobody but their owner. The post is out all the same.
func TestVisibilityYouTubeHasChosen(t *testing.T) {
	for shown, remark := range map[string]string{
		"unlisted": "", // as the author wanted
		"private":  "YouTube đang để video ở chế độ Riêng tư",
		"public":   "YouTube đang để video ở chế độ Công khai",
		"":         "",
		"new word": "",
	} {
		y, a := newFakeYouTube(t)
		y.Put(youtubetest.Video{ID: "video000009", Status: map[string]string{"uploadStatus": "processed", "privacyStatus": shown}})
		p := newPost(t, a, 100)
		p.handle = domain.PublishHandle{keyVideo: "video000009"}
		result, err := p.publish(t.Context())
		if err != nil || result.ExternalPostID != "video000009" || result.Remark != remark || strings.Contains(result.Steps[0].RawResponse, `"privacy"`) != (remark != "") {
			t.Errorf("%q: %+v, %v", shown, result, err)
		}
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
