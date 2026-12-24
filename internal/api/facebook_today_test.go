package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// These tests pin what clients read about Facebook. They were written before other platforms could publish, which may
// add to it and never change it.

func TestUsageOfAPage(t *testing.T) {
	f := newPublishFixture(t, func(r *http.Request) (*http.Response, error) {
		resp, err := graphOK(r)
		resp.Header.Set("X-Page-Usage", `{"call_count":28,"total_time":25,"total_cputime":14}`)
		return resp, err
	}, nil)
	usage := func() [3]int {
		var got struct{ Channels []domain.Channel }
		decode(t, doJSON(t, f.Server, f.h, "GET", "/api/v1/channels", "", ""), &got)
		if len(got.Channels) != 1 {
			t.Fatalf("%d channels", len(got.Channels))
		}
		return [3]int{got.Channels[0].RateLimitCallCount, got.Channels[0].RateLimitTotalTime, got.Channels[0].RateLimitTotalCPU}
	}
	if got := usage(); got != [3]int{} {
		t.Fatalf("usage before the first post: %v", got)
	}
	post := f.post(t, domain.PostStatusScheduled)
	if rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if got := usage(); got != [3]int{28, 25, 14} {
		t.Fatalf("usage after a post: %v", got)
	}

	if rec := doJSON(t, f.Server, f.h, "DELETE", "/api/v1/channels/"+f.channel.ID, "", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	f.channel = facebookChannel(t, f.Server, "") // the same Page once more
	if got := usage(); got != [3]int{} {
		t.Fatalf("usage of the Page that was deleted: %v", got)
	}
}

func TestJSONOfAFacebookPost(t *testing.T) {
	f := newPublishFixture(t, graphOK, nil)
	times := regexp.MustCompile(`"\d{4}-\d\d-\d\dT[^"]+"`)
	want := func(post *domain.Post, status, dates, rest string) {
		t.Helper()
		var got struct{ Post json.RawMessage }
		decode(t, doJSON(t, f.Server, f.h, "GET", "/api/v1/posts/"+post.ID, "", ""), &got)
		want := `{"id":"` + post.ID + `","organization_id":"` + domain.DefaultOrganizationID + `","delete_after_publish":false,"channel_id":"` + f.channel.ID +
			`","channel_name":"Shop A","platform":"FACEBOOK","external_channel_id":"321","content":"x","media_type":"NONE","media_urls":[],"status":"` + status +
			`","queue_tier":"FAST","scheduled_at":"TIME",` + dates + `"max_retries":3,` + rest
		if got := times.ReplaceAllString(string(got.Post), `"TIME"`); got != want {
			t.Fatalf("the post reads differently\n got %s\nwant %s", got, want)
		}
	}
	const created = `"created_by":"` + domain.DefaultUserID + `","created_at":"TIME","updated_at":"TIME","publication_unconfirmed":`
	post := f.post(t, domain.PostStatusScheduled)
	want(post, "SCHEDULED", `"retry_count":0,`, created+`false}`)
	if rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	want(post, "PUBLISHED", `"published_at":"TIME","external_post_id":"321_654","retry_count":0,`, created+`false}`)
	want(f.unconfirmed(t), "FAILED", `"retry_count":1,`, `"last_error_message":"outcome unknown: test",`+created+`true}`)
}

// A Page near its limit costs a post five minutes and no attempt. The caller who waits hears it at once, and one who does
// not wait gets the answer of every post.
func TestPublishNowForAPageNearItsLimit(t *testing.T) {
	const throttled = "Throttled: Channel rate-limit usage is 95% (threshold 80%), delayed 5m"
	f := newPublishFixture(t, graphOK, nil)
	if err := f.redis.SaveChannelRateLimit(f.ctx, "321", domain.RateLimitUsage{CallCount: 95}); err != nil {
		t.Fatal(err)
	}
	post := f.post(t, domain.PostStatusScheduled)
	rec := doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now?sync=true", "", "")
	stored := f.read(t, post.ID)
	if stored.Status != domain.PostStatusFailed || stored.RetryCount != 0 || stored.LastErrorCode != 32 || stored.LastErrorMessage != throttled || stored.NextRetryAt == nil {
		t.Fatalf("stored %+v", stored)
	}
	if wait := time.Until(*stored.NextRetryAt); wait > 5*time.Minute || wait < 4*time.Minute+50*time.Second {
		t.Fatalf("tried again in %s", wait)
	}
	of, _ := json.Marshal(stored)
	want := fmt.Sprintf(`{"error":%q,"post":%s,"publication_unconfirmed":false,"publish_logs":null}`, throttled, of)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusBadGateway || got != want {
		t.Fatalf("answered %d\n got %s\nwant %s", rec.Code, got, want)
	}

	post = f.post(t, domain.PostStatusScheduled)
	rec = doJSON(t, f.Server, f.h, "POST", "/api/v1/posts/"+post.ID+"/publish-now", "", "")
	want = fmt.Sprintf(`{"message":"Post enqueued to priority queue (FAST)","post_id":%q,"queue_tier":"FAST"}`, post.ID)
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusAccepted || got != want {
		t.Fatalf("answered %d\n got %s\nwant %s", rec.Code, got, want)
	}
	if stored := f.read(t, post.ID); stored.Status != domain.PostStatusQueued || f.sent != 0 {
		t.Fatalf("%s after %d requests", stored.Status, f.sent)
	}
}
