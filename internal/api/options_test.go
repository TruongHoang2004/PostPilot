package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/platform/facebook"
)

// titledPlatform is a platform whose posts need a title.
type titledPlatform struct{ videoPlatform }

func (titledPlatform) Platform() domain.PlatformType { return "TITLED" }
func (titledPlatform) Describe() domain.PlatformDescriptor {
	return domain.PlatformDescriptor{Platform: "TITLED", DisplayName: "Titled", AccountNoun: "Studio", MediaTypes: []string{domain.MediaTypeNone, domain.MediaTypeVideo}}
}

func (titledPlatform) NormalizeOptions(raw json.RawMessage) (json.RawMessage, error) {
	var o struct {
		Title string `json:"title,omitempty"`
	}
	if err := domain.DecodeOptions(raw, &o); err != nil {
		return nil, errors.New("Titled options: " + err.Error())
	}
	o.Title = domain.CleanLine(o.Title)
	return json.Marshal(o)
}

func (titledPlatform) CheckPost(d domain.PostDraft) error {
	if !strings.Contains(string(d.Options), "title") {
		return errors.New("Titled needs a title")
	}
	return nil
}

func titledServer(t *testing.T) (s *Server, h http.Handler, page, studio string) {
	t.Helper()
	base, _, store := setupTestServer(t)
	fb := facebook.NewClient(base.cfg.FBGraphBaseURL, base.cfg.FBGraphVersion).WithHTTPClient(&http.Client{Transport: testGraphTransport{}})
	registry, err := domain.NewPublisherRegistry(facebook.NewPublisherAdapter(fb), titledPlatform{})
	if err != nil {
		t.Fatal(err)
	}
	s = NewServer(base.cfg, store, base.redis, base.cipher, testCreds(store, base.cipher, registry), registry, fb, base.s3, base.aiGen, base.notifier, base.processor, base.logger)
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	for _, c := range []struct {
		platform domain.PlatformType
		id       *string
	}{{domain.PlatformFacebook, &page}, {"TITLED", &studio}} {
		ch, err := store.UpsertChannel(ctx, &domain.Channel{Platform: c.platform, ExternalID: string(c.platform), Name: strings.ToLower(string(c.platform)), EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
		if err != nil {
			t.Fatal(err)
		}
		*c.id = ch.ID
	}
	return s, s.Handler(), page, studio
}

// platform_options in requests and answers of posts: one JSON contract for every endpoint that takes or shows them.
func TestPlatformOptionsOfPosts(t *testing.T) {
	s, h, page, studio := titledServer(t)
	at := time.Now().Add(240 * time.Hour).UTC().Format(time.RFC3339)
	do := func(method, path, body string, status int) string {
		t.Helper()
		rec := callAPI(t, s, h, method, path, body)
		if rec.Code != status {
			t.Fatalf("%s %s %s: got %d %s, want %d", method, path, body, rec.Code, rec.Body, status)
		}
		return rec.Body.String()
	}
	has := func(what, body, part string, want bool) {
		t.Helper()
		if strings.Contains(body, part) != want {
			t.Fatalf("%s: %q in the answer should be %v\n%s", what, part, want, body)
		}
	}
	id := func(body string) string {
		t.Helper()
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(body), &p); err != nil || p.ID == "" {
			t.Fatal(body, err)
		}
		return p.ID
	}
	const a, b = `"platform_options":{"TITLED":{"title":"A"}}`, `"platform_options":{"TITLED":{"title":"B"}}`

	plain := id(do("POST", "/api/v1/posts", `{"channel_id":"`+page+`","content":"hi","scheduled_at":"`+at+`","platform_options":null}`, 201))
	has("a Facebook post", do("GET", "/api/v1/posts/"+plain, "", 200), "platform_options", false)

	fresh := `{"channel_id":"` + studio + `","content":"hi","scheduled_at":"` + at + `",`
	has("no options", do("POST", "/api/v1/posts", fresh+`"submit_for_approval":false}`, 400), `"Titled needs a title (channel titled)"`, true)
	has("a list", do("POST", "/api/v1/posts", fresh+`"platform_options":[]}`, 400), `"invalid json body"`, true)
	created := do("POST", "/api/v1/posts", fresh+`"platform_options":{"TITLED":{"title":" A "}}}`, 201)
	has("created", created, a, true)
	post := "/api/v1/posts/" + id(created)
	has("read", do("GET", post, "", 200), a, true)
	has("listed", do("GET", "/api/v1/posts?channel_id="+studio, "", 200), a, true)

	for _, c := range []struct {
		body   string
		status int
		want   string
	}{
		{`{"content":"new"}`, 200, a},
		{`{"content":"newer","platform_options":null}`, 200, a},
		{`{"platform_options":{"TITLED":{"title":"A"}}}`, 200, a},
		{`{"platform_options":{}}`, 400, `"Titled needs a title (channel titled)"`},
		{`{"platform_options":{"FACEBOOK":{}}}`, 400, `"platform_options may only name TITLED, the platform of this post"`},
		{`{"platform_options":{"TITLED":{"title":"B"}}}`, 200, b},
	} {
		has("edit "+c.body, do("PATCH", post, c.body, c.status), c.want, true)
	}
	has("after the edits", do("GET", post, "", 200), b, true)

	draft := "/api/v1/posts/" + id(do("POST", "/api/v1/posts", fresh+`"submit_for_approval":true,"platform_options":{"TITLED":{"title":"B"}}}`, 201))
	do("POST", draft+"/review", `{"action":"REJECTED"}`, 200)
	has("sent again", do("POST", draft+"/submit-approval", `{"platform_options":{"TITLED":{"title":"A"}}}`, 200), a, true)

	bulk := func(options string) string {
		return `{"channel_id":"` + studio + `","items":[{"content":"1","scheduled_at":"` + at + `","platform_options":{"TITLED":{"title":"A"}}},{"content":"2","scheduled_at":"` + at + `"` + options + `}]}`
	}
	for _, path := range []string{"/api/v1/posts/bulk/preview", "/api/v1/posts/bulk"} {
		has(path, do("POST", path, bulk(""), 400), `"items[1]: Titled needs a title (channel titled)"`, true)
	}
	do("POST", "/api/v1/posts/bulk/preview", bulk(`,"platform_options":{"TITLED":{"title":"B"}}`), 200)
	series := do("POST", "/api/v1/posts/bulk", bulk(`,"platform_options":{"TITLED":{"title":"B"}}`), 201)
	has("bulk", series, a, true)
	has("bulk", series, b, true)
}

func TestPlatformOptionsOfLibraryItems(t *testing.T) {
	s, h, page, studio := titledServer(t)
	do := func(method, path, body string, status int, want string) string {
		t.Helper()
		rec := callAPI(t, s, h, method, path, body)
		if rec.Code != status || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s %s %s: got %d %s, want %d with %s", method, path, body, rec.Code, rec.Body, status, want)
		}
		return rec.Body.String()
	}
	if got := do("POST", "/api/v1/library", `{"content":"plain"}`, 201, `"id"`); strings.Contains(got, "platform_options") {
		t.Fatal(got)
	}
	var item domain.LibraryItem
	if err := json.Unmarshal([]byte(do("POST", "/api/v1/library", `{"content":"hi","platform_options":{"TITLED":{}}}`, 201, `"platform_options":{"TITLED":{}}`)), &item); err != nil {
		t.Fatal(err)
	}
	path, when := "/api/v1/library/"+item.ID, `"scheduled_at":"`+time.Now().Add(240*time.Hour).UTC().Format(time.RFC3339)+`"}`
	do("POST", "/api/v1/library", `{"content":"hi","platform_options":{"TITLED":{"name":"x"}}}`, 400, `Titled options: unknown field \"name\"`)
	do("PATCH", path, `{"title":"t"}`, 200, `"platform_options":{"TITLED":{}}`)
	do("POST", path+"/schedule", `{"channel_id":"`+studio+`",`+when, 400, "Titled needs a title (channel titled)")
	do("PATCH", path, `{"platform_options":{"TITLED":{"title":"A"}}}`, 200, `"platform_options":{"TITLED":{"title":"A"}}`)
	do("GET", path, "", 200, `"platform_options":{"TITLED":{"title":"A"}}`)
	do("GET", "/api/v1/library", "", 200, `"platform_options":{"TITLED":{"title":"A"}}`)
	do("POST", path+"/schedule", `{"channel_id":"`+studio+`",`+when, 201, `"platform_options":{"TITLED":{"title":"A"}}`)
	if got := do("POST", path+"/schedule", `{"channel_id":"`+page+`",`+when, 201, `"posts"`); strings.Contains(got, "platform_options") {
		t.Fatalf("a Facebook post got options of another platform: %s", got)
	}
	if got := do("PATCH", path, `{"platform_options":{}}`, 200, `"id"`); strings.Contains(got, "platform_options") {
		t.Fatal(got)
	}
}
