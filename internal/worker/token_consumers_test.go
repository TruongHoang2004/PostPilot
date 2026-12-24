package worker

import (
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// These tests pin what each worker path does today with a Facebook token that cannot be decrypted, is refused, or
// cannot be checked. They were written before the credential helper existed and must keep passing unchanged:
// Facebook channels have no refresh token, so nothing may change for them.

const undecryptable = "bm90IGEgcmVhbCBjaXBoZXJ0ZXh0IGZvciB0aGlzIGtleQ==" // valid base64, wrong ciphertext

func decryptError(t *testing.T, f *messageFixture) string {
	t.Helper()
	_, err := f.cipher.Decrypt(undecryptable)
	if err == nil {
		t.Fatal("the fixture ciphertext must not decrypt")
	}
	return err.Error()
}

func (f *messageFixture) breakToken(t *testing.T) {
	t.Helper()
	ch := *f.channel
	ch.EncryptedAccessToken = undecryptable
	if _, err := f.store.UpsertChannel(f.ctx, &ch); err != nil {
		t.Fatal(err)
	}
}

func (f *messageFixture) wantChannel(t *testing.T, status string, checked bool) {
	t.Helper()
	ch, err := f.store.GetChannelByID(f.ctx, f.channel.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ch.TokenStatus != status || (ch.LastCheckedAt != nil) != checked {
		t.Fatalf("channel status %q checked %v, want %q checked %v", ch.TokenStatus, ch.LastCheckedAt, status, checked)
	}
}

func (f *messageFixture) wantFailedPost(t *testing.T, id string, code int, message string) {
	t.Helper()
	post, err := f.store.GetPostByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if post.Status != domain.PostStatusFailed || post.NextRetryAt != nil || post.LastErrorCode != code || post.LastErrorMessage != message {
		t.Fatalf("post = %s retry %v code %d %q, want FAILED without retry, code %d %q", post.Status, post.NextRetryAt, post.LastErrorCode, post.LastErrorMessage, code, message)
	}
}

func noGraph(t *testing.T) http.HandlerFunc {
	return func(_ http.ResponseWriter, r *http.Request) { t.Errorf("unexpected Graph call %s", r.URL.Path) }
}

func TestFacebookPublishWithUndecryptableToken(t *testing.T) {
	f := newMessageFixture(t, noGraph(t))
	f.breakToken(t)
	post := f.post(t)
	want := decryptError(t, f)
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
	f.wantFailedPost(t, post.ID, 0, "token decryption error: "+want)
	f.wantChannel(t, domain.TokenStatusActive, false)
	f.wantTexts(t, "❌ Đăng lỗi · Shop A\nKhâu: Kiểm tra kết nối Page\nLý do: Page mất kết nối, cần kết nối lại Facebook")
}

func TestFacebookPublishRefusedTokenDisconnectsAtOnce(t *testing.T) {
	calls := 0
	f := newMessageFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		graphError(w, http.StatusBadRequest, 190, "token expired")
	})
	post := f.post(t)
	if err := f.processor().ProcessPostByID(f.ctx, post.ID); err == nil {
		t.Fatal("want a publish error")
	}
	f.wantFailedPost(t, post.ID, 190, "meta graph api error (http=400, code=190, subcode=0, type=OAuthException, trace=T1): token expired")
	f.wantChannel(t, domain.TokenStatusExpired, true)
	if calls != 1 {
		t.Fatalf("Graph called %d times", calls)
	}
}

func TestFacebookCommentRetryWithUndecryptableToken(t *testing.T) {
	f := newMessageFixture(t, noGraph(t))
	post := f.post(t, "first")
	if err := f.store.MarkPostPublished(f.ctx, post.ID, "321_654", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	comments, _ := f.store.ListPostComments(f.ctx, post.ID)
	if err := f.store.SetPostCommentResult(f.ctx, comments[0].ID, domain.CommentFailed, "", "before"); err != nil {
		t.Fatal(err)
	}
	f.breakToken(t)
	if tried, err := f.processor().RetryFailedComments(f.ctx, post.ID); tried != 0 || err == nil || err.Error() != "token decryption error" {
		t.Fatalf("tried %d, error %v", tried, err)
	}
	comments, _ = f.store.ListPostComments(f.ctx, post.ID)
	if comments[0].Status != domain.CommentFailed {
		t.Fatalf("comment status = %s", comments[0].Status)
	}
	f.wantChannel(t, domain.TokenStatusActive, false)
	f.wantTexts(t)
}

func TestFacebookTokenCheckOutcomes(t *testing.T) {
	disconnected := []string{"❌ Page mất kết nối · Shop A\nCần kết nối lại Facebook"}
	answer := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}
	}
	for _, tc := range []struct {
		name    string
		graph   http.HandlerFunc
		broken  bool
		status  string
		checked bool
		texts   []string
	}{
		{"valid", answer(`{"data":{"is_valid":true}}`), false, domain.TokenStatusActive, true, nil},
		{"invalid", answer(`{"data":{"is_valid":false}}`), false, domain.TokenStatusExpired, true, disconnected},
		{"provider error", func(w http.ResponseWriter, _ *http.Request) { graphError(w, 500, 2, "down") }, false, domain.TokenStatusExpired, true, disconnected},
		{"undecryptable", nil, true, domain.TokenStatusActive, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.graph == nil {
				tc.graph = noGraph(t)
			}
			f := newMessageFixture(t, tc.graph)
			if tc.broken {
				f.breakToken(t)
			}
			f.scheduler().CheckAllChannelTokens(f.ctx)
			f.wantChannel(t, tc.status, tc.checked)
			if len(tc.texts)+len(f.texts) > 0 && !reflect.DeepEqual(f.texts, tc.texts) {
				t.Fatalf("alerts = %q, want %q", f.texts, tc.texts)
			}
		})
	}
}

type brokenTransport struct{}

func (brokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network is down")
}

func TestFacebookTokenCheckTransportErrorDisconnects(t *testing.T) {
	f := newMessageFixture(t, noGraph(t))
	f.registry = testRegistry(t, facebook.NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{Transport: brokenTransport{}}))
	f.scheduler().CheckAllChannelTokens(f.ctx)
	f.wantChannel(t, domain.TokenStatusExpired, true)
	f.wantTexts(t, "❌ Page mất kết nối · Shop A\nCần kết nối lại Facebook")
}

func TestFacebookPageHealthWithUndecryptableToken(t *testing.T) {
	f := newMessageFixture(t, noGraph(t))
	f.breakToken(t)
	ch, _ := f.store.GetChannelByID(f.ctx, f.channel.ID)
	_, err := f.scheduler().HealthCollector().CollectChannel(f.ctx, *ch)
	if err == nil || err.Error() != "decrypt page token: "+decryptError(t, f) || strings.Contains(err.Error(), undecryptable) {
		t.Fatalf("error = %v", err)
	}
	f.wantChannel(t, domain.TokenStatusActive, false)
	f.wantTexts(t)
}
