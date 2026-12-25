package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func (p *expiringPlatform) Revoke(_ context.Context, _ domain.OAuthApp, held domain.TokenGrant) error {
	p.revoked = append(p.revoked, held)
	return p.revokeErr
}

// started is a post of the channel that is being published.
func (f *expiringFixture) started(t *testing.T, ch *domain.Channel) *domain.Post {
	t.Helper()
	post, err := f.s.store.CreatePost(f.tenant(t), &domain.Post{ChannelID: ch.ID, Content: "x", MediaType: domain.MediaTypeNone, Status: domain.PostStatusQueued, ScheduledAt: time.Now(), MaxRetries: 3})
	if err != nil {
		t.Fatal(err)
	}
	if post, err = f.s.store.StartPost(f.tenant(t), post.ID, post.PublishRun, "run"); err != nil {
		t.Fatal(err)
	}
	return post
}

func (f *expiringFixture) delete(t *testing.T, id, query string) (int, string) {
	t.Helper()
	code, body := callAsOwner(t, f.s, f.h, http.MethodDelete, "/api/v1/channels/"+id+query)
	f.noSecrets(t, body)
	return code, body
}

// PostPilot gives up its access when such a channel is deleted, and asks first if posts are on their way.
func TestDeleteAChannelWithRenewableAccess(t *testing.T) {
	const (
		busy = `{"error":"posts of this channel are on their way to the platform; add ?abandon=true to delete the channel all the same","open_posts":1}`
		gone = `{"access_revoked":true,"channel_id":"CHANNEL","message":"Channel deleted successfully"}`
	)
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	post := f.started(t, ch)
	for _, query := range []string{"", "?abandon=1", "?abandon="} {
		if code, body := f.delete(t, ch.ID, query); code != http.StatusConflict || body != busy {
			t.Fatalf("%q: %d %s", query, code, body)
		}
	}
	if len(f.channels(t)) != 1 || len(f.plat.revoked) != 0 {
		t.Fatalf("a refused deletion did something: %+v", f.plat.revoked)
	}

	if code, body := f.delete(t, ch.ID, "?abandon=true"); code != http.StatusOK || body != strings.ReplaceAll(gone, "CHANNEL", ch.ID) {
		t.Fatalf("%d %s", code, body)
	}
	if len(f.channels(t)) != 0 {
		t.Fatal("the channel is still there")
	}
	if _, err := f.s.store.GetPostByID(f.tenant(t), post.ID); err == nil {
		t.Fatal("its post is still there")
	}
	if len(f.plat.revoked) != 1 || f.plat.revoked[0].AccessToken != "good" || f.plat.revoked[0].RefreshToken != "hush" || time.Until(f.plat.revoked[0].ExpiresAt) < 50*time.Minute {
		t.Fatalf("revoked %+v", f.plat.revoked)
	}
	logs, err := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10)
	if err != nil || len(logs) != 1 || logs[0].Action != "CHANNEL_DELETE" || logs[0].EntityType != "CHANNEL" || logs[0].EntityID != ch.ID || logs[0].UserID == nil {
		t.Fatalf("audit %+v, %v", logs, err)
	}
	if details := string(logs[0].Details); details != `{"abandoned_posts":1,"name":"Studio One","platform":"TESTPLAT"}` {
		t.Fatalf("audit details %s", details)
	}
	if code, _ := f.delete(t, ch.ID, "?abandon=true"); code != http.StatusForbidden && code != http.StatusNotFound {
		t.Fatalf("deleted twice: %d", code)
	}
}

// Nothing keeps a channel that nobody publishes on, not even a platform that does not answer.
func TestDeleteAChannelWhoseAccessStays(t *testing.T) {
	for name, arrange := range map[string]func(*expiringFixture){
		"the platform does not confirm": func(f *expiringFixture) { f.plat.revokeErr = errProviderLeak },
		"no application":                func(f *expiringFixture) { f.app = false },
	} {
		t.Run(name, func(t *testing.T) {
			f := newExpiringFixture(t)
			ch := f.channel(t, "good", false)
			arrange(f)
			want := fmt.Sprintf(`{"access_revoked":false,"channel_id":%q,"message":"Channel deleted successfully"}`, ch.ID)
			if code, body := f.delete(t, ch.ID, ""); code != http.StatusOK || body != want || len(f.channels(t)) != 0 {
				t.Fatalf("%d %s", code, body)
			}
			if logs, _ := f.s.store.ListAuditLogs(f.tenant(t), domain.DefaultOrganizationID, 10); len(logs) != 0 {
				t.Fatalf("audit %+v", logs)
			}
		})
	}
}

// A Page is deleted as before: at once, with whatever is on its way.
func TestDeleteAPage(t *testing.T) {
	f := newExpiringFixture(t)
	page := facebookChannel(t, f.s, "")
	f.started(t, page)
	want := fmt.Sprintf(`{"channel_id":%q,"message":"Channel deleted successfully"}`, page.ID)
	if code, body := f.delete(t, page.ID, ""); code != http.StatusOK || body != want || len(f.channels(t)) != 0 || len(f.plat.revoked) != 0 {
		t.Fatalf("%d %s", code, body)
	}
}

// Every check costs calls that all workspaces share.
func TestVerifyTokenAsksThePlatformSeldom(t *testing.T) {
	f := newExpiringFixture(t)
	ch := f.channel(t, "good", false)
	asked := 0
	f.plat.onVerify = func() { asked++ }
	verify := func() map[string]any {
		t.Helper()
		code, body := callAsOwner(t, f.s, f.h, http.MethodPost, "/api/v1/channels/"+ch.ID+"/verify-token")
		var got map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil || code != http.StatusOK {
			t.Fatalf("%d %s", code, body)
		}
		return got
	}
	if got := verify(); got["is_valid"] != true || got["debug_info"] == nil {
		t.Fatalf("first: %v", got)
	}
	for range 3 {
		if got := verify(); got["is_valid"] != true || got["token_status"] != domain.TokenStatusActive || got["last_checked_at"] == nil || got["debug_info"] != nil {
			t.Fatalf("again: %v", got)
		}
	}
	if asked != 1 {
		t.Fatalf("the platform was asked %d times", asked)
	}
	if err := f.s.store.UpdateChannelTokenStatus(f.tenant(t), ch.ID, domain.TokenStatusExpired, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := verify(); got["is_valid"] != false || got["error"] != "token invalid" || asked != 1 {
		t.Fatalf("disconnected meanwhile: %v", got)
	}
}
