package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/redis"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// These tests pin how a Facebook attempt ends: everything stored on the post, its publish logs and the operator
// message. They were first written against the code before runs existed (see run.go) and kept what did not change on
// purpose.

// graphFunc is a transport that can also fail without an answer.
type graphFunc func(*http.Request) (*http.Response, error)

func (g graphFunc) RoundTrip(r *http.Request) (*http.Response, error) { return g(r) }

func graphAnswer(write func(http.ResponseWriter)) (*http.Response, error) {
	rec := httptest.NewRecorder()
	write(rec)
	return rec.Result(), nil
}

func (f *messageFixture) useGraph(t *testing.T, g graphFunc, timeout time.Duration) {
	t.Helper()
	f.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: g, Timeout: timeout}))
}

// attempt is what an ended attempt leaves behind. next is the planned wait, 0 for none.
type attempt struct {
	status  string
	retries int
	next    time.Duration
	code    int
	message string
	unknown bool
	texts   []string
	logs    []string // "action http code"
}

func (f *messageFixture) wantAttempt(t *testing.T, id string, want attempt) {
	t.Helper()
	post, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	got := attempt{status: post.Status, retries: post.RetryCount, code: post.LastErrorCode, unknown: post.OutcomeUnknown, texts: f.texts,
		message: strings.TrimSuffix(post.LastErrorMessage, " (Client.Timeout exceeded while awaiting headers)")} // net/http adds it in most runs only
	if post.NextRetryAt != nil {
		got.next = time.Until(*post.NextRetryAt).Round(10 * time.Second)
	}
	logs, err := f.store.ListPublishLogsByPost(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range logs {
		got.logs = append(got.logs, fmt.Sprintf("%s %d %d", l.Action, l.HTTPStatus, l.ErrorCode))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the attempt ended differently\n got: %+v\nwant: %+v", got, want)
	}
}

func (f *messageFixture) postIn(t *testing.T, status string, retries int, change func(*domain.Post)) *domain.Post {
	t.Helper()
	draft := &domain.Post{ChannelID: f.channel.ID, Content: "hello", MediaType: domain.MediaTypeNone, Status: status,
		ScheduledAt: time.Now().UTC().Add(-time.Minute), RetryCount: retries, MaxRetries: 3}
	if change != nil {
		change(draft)
	}
	post, err := f.store.CreatePost(f.ctx, draft)
	if err != nil {
		t.Fatal(err)
	}
	if post.Status != status || post.RetryCount != retries {
		t.Fatalf("set-up: post is %s with %d retries", post.Status, post.RetryCount)
	}
	return post
}

func TestFacebookAttemptOutcomes(t *testing.T) {
	refuse := func(status, code int, message string) graphFunc {
		return func(*http.Request) (*http.Response, error) {
			return graphAnswer(func(w http.ResponseWriter) { graphError(w, status, code, message) })
		}
	}
	const feed = `Post "https://graph.facebook.com/v20.0/321/feed": `
	graphMessage := func(http, code int, message string) string {
		return fmt.Sprintf("meta graph api error (http=%d, code=%d, subcode=0, type=OAuthException, trace=T1): %s", http, code, message)
	}
	failed := func(stage, reason string, tail ...string) []string {
		return []string{strings.Join(append([]string{"❌ Đăng lỗi · Shop A", "Khâu: " + stage, "Lý do: " + reason}, tail...), "\n")}
	}
	album := func(p *domain.Post) {
		p.MediaType, p.MediaURLs = domain.MediaTypeAlbum, []string{"https://cdn.example/1.jpg", "https://cdn.example/2.jpg", "https://cdn.example/3.jpg"}
	}
	unclear := []string{"⚠️ Chưa rõ đã đăng hay chưa · Shop A\nLý do: Facebook không trả lời rõ ràng\nKiểm tra Page trước khi đăng lại"}
	photos := 0

	for _, tc := range []struct {
		name    string
		retries int
		change  func(*domain.Post)
		graph   graphFunc
		timeout time.Duration
		want    attempt
	}{
		{name: "temporary error, first attempt", graph: refuse(500, 2, "try later"),
			want: attempt{status: "FAILED", retries: 1, next: time.Minute, code: 2, message: graphMessage(500, 2, "try later"), logs: []string{"PUBLISH_FEED 500 2"}}},
		{name: "temporary error, second attempt", retries: 1, graph: refuse(500, 2, "try later"),
			want: attempt{status: "FAILED", retries: 2, next: 5 * time.Minute, code: 2, message: graphMessage(500, 2, "try later"), logs: []string{"PUBLISH_FEED 500 2"}}},
		{name: "temporary error, last attempt", retries: 2, graph: refuse(500, 2, "try later"),
			want: attempt{status: "FAILED", retries: 3, code: 2, message: graphMessage(500, 2, "try later"), logs: []string{"PUBLISH_FEED 500 2"},
				texts: failed("Đăng bài viết", "try later (mã 2)", "Đã thử 3 lần")}},
		{name: "page limit reached", graph: refuse(400, 32, "Page request limit reached"),
			want: attempt{status: "FAILED", retries: 1, next: time.Minute, code: 32, message: graphMessage(400, 32, "Page request limit reached"), logs: []string{"PUBLISH_FEED 400 32"}}},
		{name: "permission error after a retry", retries: 1, graph: refuse(403, 200, "no permission"),
			want: attempt{status: "FAILED", retries: 2, code: 200, message: graphMessage(403, 200, "no permission"), logs: []string{"PUBLISH_FEED 403 200"},
				texts: failed("Đăng bài viết", "Page thiếu quyền, cần kết nối lại Facebook", "Đã thử 2 lần")}},
		{name: "second photo of an album refused", change: album,
			graph: func(*http.Request) (*http.Response, error) {
				photos++
				return graphAnswer(func(w http.ResponseWriter) {
					if photos == 2 {
						graphError(w, 400, 324, "missing image")
						return
					}
					graphID(w, fmt.Sprintf("photo-%d", photos))
				})
			},
			want: attempt{status: "FAILED", retries: 1, code: 324, message: graphMessage(400, 324, "missing image"),
				logs:  []string{"UPLOAD_ALBUM_PHOTO_1 200 0", "UPLOAD_ALBUM_PHOTO_2 400 324"},
				texts: failed("Tải ảnh 2 của album", "missing image (mã 324)")}},
		// The publishing request was sent and nobody knows its result: the post is not sent again without a person.
		{name: "network error on the publishing request",
			graph: func(*http.Request) (*http.Response, error) { return nil, errors.New("connection reset by peer") },
			want: attempt{status: "FAILED", retries: 1, unknown: true, message: "outcome unknown: " + feed + "connection reset by peer", logs: []string{"PUBLISH_FEED 0 0"},
				texts: unclear}},
		{name: "time-out of the publishing request", timeout: 20 * time.Millisecond,
			graph: func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() },
			want: attempt{status: "FAILED", retries: 1, unknown: true, message: "outcome unknown: " + feed + "context deadline exceeded", logs: []string{"PUBLISH_FEED 0 0"},
				texts: unclear}},
		{name: "answer without an id",
			graph: func(*http.Request) (*http.Response, error) {
				return graphAnswer(func(w http.ResponseWriter) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true}) })
			},
			want: attempt{status: "FAILED", retries: 1, unknown: true, message: "outcome unknown: publisher returned empty result without error", logs: []string{"PUBLISH_FEED 200 0"},
				texts: unclear}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMessageFixture(t, noGraph(t))
			f.useGraph(t, tc.graph, tc.timeout)
			post := f.postIn(t, domain.PostStatusScheduled, tc.retries, tc.change)
			if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
				t.Fatal("want the platform's error")
			}
			f.wantAttempt(t, post.ID, tc.want)
		})
	}
}

// An answer whose connection breaks counts as far as it was read.
func TestFacebookAnswersThatAreCut(t *testing.T) {
	broken := func(status int, body string) graphFunc {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(io.MultiReader(strings.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF)))}, nil
		}
	}
	long := `{"id":"321_654","more":"` + strings.Repeat("x", 9<<20) + `"}`
	published := attempt{status: "PUBLISHED", texts: []string{"✅ Đã đăng · Shop A\nhttps://facebook.com/321_654"}, logs: []string{"PUBLISH_FEED 200 0"}}
	unclear := attempt{status: "FAILED", retries: 1, unknown: true, message: "outcome unknown: publisher returned empty result without error",
		logs: []string{"PUBLISH_FEED 200 0"}, texts: []string{"⚠️ Chưa rõ đã đăng hay chưa · Shop A\nLý do: Facebook không trả lời rõ ràng\nKiểm tra Page trước khi đăng lại"}}
	for name, tc := range map[string]struct {
		graph graphFunc
		want  attempt
	}{
		"complete, cut afterwards": {broken(200, `{"id":"321_654"}`), published},
		// Until limits came, any length was read: an answer of Facebook has a few hundred bytes.
		"9 MiB": {func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(long))}, nil
		}, unclear},
		"200, cut in the middle": {broken(200, `{"id":"321_6`), unclear},
		"400, cut in the middle": {broken(400, `{"error":{"message":"no perm`), attempt{status: "FAILED", retries: 1, message: "meta graph api error (http=400, code=0, subcode=0, type=, trace=): unexpected error from meta graph api",
			logs: []string{"PUBLISH_FEED 400 0"}, texts: []string{"❌ Đăng lỗi · Shop A\nKhâu: Đăng bài viết\nLý do: unexpected error from meta graph api (mã 0)"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMessageFixture(t, noGraph(t))
			f.useGraph(t, tc.graph, 0)
			post := f.postIn(t, domain.PostStatusScheduled, 0, nil)
			if err := f.processor().ProcessPostByID(f.ctx, post.ID); (err == nil) != (tc.want.status == domain.PostStatusPublished) {
				t.Fatal(err)
			}
			f.wantAttempt(t, post.ID, tc.want)
		})
	}
}

// The checks before a publish: a channel over its limit, a disconnected channel, a platform without an adapter.
func TestChecksBeforePublishing(t *testing.T) {
	const throttled = "Throttled: Channel rate-limit usage is 95% (threshold 80%), delayed 5m"
	checks := []struct {
		name    string
		arrange func(t *testing.T, f *messageFixture, r *redis.Client)
		want    func(f *messageFixture, retries int) attempt
	}{
		{"over the limit", func(t *testing.T, f *messageFixture, r *redis.Client) {
			if err := r.SaveChannelRateLimit(f.ctx, "321", domain.RateLimitUsage{CallCount: 95}); err != nil {
				t.Fatal(err)
			}
		}, func(_ *messageFixture, retries int) attempt {
			if retries == 3 { // no attempt left: the due scan would never take the post again
				return attempt{status: "FAILED", retries: retries, code: 32, message: throttled,
					texts: []string{"❌ Đăng lỗi · Shop A\nKhâu: Kiểm tra kết nối Page\nLý do: đã chạm giới hạn của Facebook\nĐã thử 3 lần"}}
			}
			return attempt{status: "FAILED", retries: retries, next: 5 * time.Minute, code: 32, message: throttled}
		}},
		{"disconnected", func(t *testing.T, f *messageFixture, _ *redis.Client) {
			if err := f.store.UpdateChannelTokenStatus(f.ctx, f.channel.ID, domain.TokenStatusExpired, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		}, func(_ *messageFixture, retries int) attempt {
			return attempt{status: "FAILED", retries: retries, code: 190, message: "channel Shop A (321) is inactive or token status is EXPIRED",
				texts: []string{"❌ Đăng lỗi · Shop A\nKhâu: Kiểm tra kết nối Page\nLý do: Page mất kết nối, cần kết nối lại Facebook"}}
		}},
		{"no adapter", func(t *testing.T, f *messageFixture, _ *redis.Client) {
			registry, err := domain.NewPublisherRegistry(stubPlatform{})
			if err != nil {
				t.Fatal(err)
			}
			f.registry = registry
		}, func(_ *messageFixture, retries int) attempt {
			return attempt{status: "FAILED", retries: retries, message: "no publisher adapter registered for platform FACEBOOK",
				texts: []string{"❌ Đăng lỗi · Shop A\nKhâu: Kiểm tra kết nối Kênh\nLý do: no publisher adapter registered for platform FACEBOOK"}}
		}},
	}
	for _, check := range checks {
		for _, tc := range []struct {
			status  string
			retries int
			written bool
		}{
			{domain.PostStatusScheduled, 0, true},
			{domain.PostStatusQueued, 1, true},
			{domain.PostStatusFailed, 1, true},
			// An old job never touches a post that is not queued.
			{domain.PostStatusDraft, 0, false},
			{domain.PostStatusPendingApproval, 0, false},
			{domain.PostStatusRejected, 0, false},
			{domain.PostStatusProcessing, 0, false},
			{domain.PostStatusPublished, 0, false},
			{domain.PostStatusCancelled, 0, false},
			{domain.PostStatusQueued, 3, true},
		} {
			t.Run(fmt.Sprintf("%s/%s/%d", check.name, tc.status, tc.retries), func(t *testing.T) {
				f := newMessageFixture(t, noGraph(t))
				r := redis.NewInMemoryClient()
				check.arrange(t, f, r)
				post := f.postIn(t, tc.status, tc.retries, nil)
				err := NewProcessor(f.cfg, f.store, r, testCreds(f.store, f.cipher, f.registry), f.registry, f.notif, f.logger).ProcessPostByID(f.ctx, post.ID)
				if (err != nil) != tc.written {
					t.Fatalf("error %v", err)
				}
				want := attempt{status: tc.status, retries: tc.retries}
				if tc.written {
					want = check.want(f, tc.retries)
				}
				f.wantAttempt(t, post.ID, want)
			})
		}
	}
}
