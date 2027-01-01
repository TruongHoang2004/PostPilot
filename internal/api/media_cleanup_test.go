package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/mcp"
)

// Bucket URLs whose media asset is gone (cleaned up after publishing) must be refused with 422 wherever a
// post or library item is saved. URLs outside the bucket are never checked.

const testBucket = "https://media.test"

type deadMediaFixture struct {
	srv     *Server
	handler http.Handler
	store   *database.InMemoryStore
	ctx     context.Context
	channel string
	live    string // bucket URL with a media asset
	dead    string // bucket URL without one
}

func newDeadMediaFixture(t *testing.T) deadMediaFixture {
	t.Helper()
	srv, handler, store := setupTestServer(t)
	mem := store.(*database.InMemoryStore)
	ctx := domain.WithTenantContext(t.Context(), domain.DefaultTenantContext())
	ch, err := store.UpsertChannel(ctx, &domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "dead-media", Name: "Page", EncryptedAccessToken: "t", TokenStatus: domain.TokenStatusActive, IsActive: true})
	if err != nil {
		t.Fatal(err)
	}
	live, err := store.CreateMediaAsset(ctx, &domain.MediaAsset{FileName: "live.png", StorageKey: "uploads/live.png", PublicURL: testBucket + "/uploads/live.png", MimeType: "image/png"})
	if err != nil {
		t.Fatal(err)
	}
	mem.SetOwnedMediaBaseURL(testBucket)
	return deadMediaFixture{srv: srv, handler: handler, store: mem, ctx: ctx, channel: ch.ID, live: live.PublicURL, dead: testBucket + "/uploads/gone.png"}
}

func (f deadMediaFixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, f.srv, f.handler, method, path, body, "")
}

func expect422(t *testing.T, rec *httptest.ResponseRecorder, dead string) {
	t.Helper()
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), dead) {
		t.Fatalf("expected 422 naming %s, got %d: %s", dead, rec.Code, rec.Body.String())
	}
}

func future() string { return time.Now().UTC().Add(48 * time.Hour).Truncate(time.Minute).Format(time.RFC3339) }

func TestCreateAndUpdatePostWithDeletedMediaIs422(t *testing.T) {
	f := newDeadMediaFixture(t)
	post := func(urls string) string {
		return fmt.Sprintf(`{"channel_id":"%s","content":"x","media_type":"ALBUM","media_urls":%s,"scheduled_at":"%s"}`, f.channel, urls, future())
	}

	expect422(t, f.do(t, http.MethodPost, "/api/v1/posts", post(fmt.Sprintf(`["%s","%s"]`, f.live, f.dead))), f.dead)
	if n := countPosts(t, f.srv, f.handler); n != 0 {
		t.Fatalf("a refused post was stored (%d posts)", n)
	}

	rec := f.do(t, http.MethodPost, "/api/v1/posts", post(fmt.Sprintf(`["%s","https://cdn.example.com/x.png"]`, f.live)))
	if rec.Code != http.StatusCreated {
		t.Fatalf("live bucket media + external URL must be accepted, got %d: %s", rec.Code, rec.Body.String())
	}
	var created domain.Post
	decode(t, rec, &created)
	id := created.ID

	expect422(t, f.do(t, http.MethodPatch, "/api/v1/posts/"+id, fmt.Sprintf(`{"media_type":"IMAGE","media_urls":["%s"]}`, f.dead)), f.dead)
	stored, err := f.store.GetPostByID(f.ctx, id)
	if err != nil || len(stored.MediaURLs) != 2 || stored.MediaURLs[0] != f.live {
		t.Fatalf("refused update changed the post: %+v %v", stored, err)
	}
}

func TestBulkAndLibraryScheduleWithDeletedMediaIs422(t *testing.T) {
	f := newDeadMediaFixture(t)

	bulk := fmt.Sprintf(`{"name":"Tuần","channel_ids":["%s"],"items":[
		{"content":"ok","media_type":"IMAGE","media_urls":["%s"],"scheduled_at":"%s"},
		{"content":"dead","media_type":"IMAGE","media_urls":["%s"],"scheduled_at":"%s"}]}`, f.channel, f.live, future(), f.dead, future())
	expect422(t, f.do(t, http.MethodPost, "/api/v1/posts/bulk", bulk), f.dead)
	if n := countPosts(t, f.srv, f.handler); n != 0 {
		t.Fatalf("bulk create must store nothing when one URL is dead, stored %d", n)
	}

	// A library item saved before its file disappeared (the check was off) cannot be scheduled any more.
	f.store.SetOwnedMediaBaseURL("")
	item := createLibraryItem(t, f.srv, f.handler, fmt.Sprintf(`{"channel_id":"%s","content":"old","media_type":"IMAGE","media_urls":["%s"]}`, f.channel, f.dead), "")
	f.store.SetOwnedMediaBaseURL(testBucket)
	expect422(t, f.do(t, http.MethodPost, "/api/v1/library/"+item.ID+"/schedule", fmt.Sprintf(`{"scheduled_at":"%s"}`, future())), f.dead)
	if n := countPosts(t, f.srv, f.handler); n != 0 {
		t.Fatalf("library schedule must store nothing, stored %d", n)
	}
}

func TestLibraryEditsWithDeletedMediaAre422(t *testing.T) {
	f := newDeadMediaFixture(t)
	expect422(t, f.do(t, http.MethodPost, "/api/v1/library", fmt.Sprintf(`{"content":"x","media_type":"IMAGE","media_urls":["%s"]}`, f.dead)), f.dead)

	item := createLibraryItem(t, f.srv, f.handler, fmt.Sprintf(`{"content":"x","media_type":"IMAGE","media_urls":["%s"]}`, f.live), "")
	expect422(t, f.do(t, http.MethodPatch, "/api/v1/library/"+item.ID, fmt.Sprintf(`{"media_type":"IMAGE","media_urls":["%s"]}`, f.dead)), f.dead)
	got, err := f.store.GetLibraryItem(f.ctx, item.ID)
	if err != nil || len(got.MediaURLs) != 1 || got.MediaURLs[0] != f.live {
		t.Fatalf("refused library edit changed the item: %+v %v", got, err)
	}
}

func TestMCPToolsWithDeletedMediaFail(t *testing.T) {
	f := newDeadMediaFixture(t)
	ts := httptest.NewServer(f.handler)
	defer ts.Close()
	resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/register", "application/json", strings.NewReader(`{"email":"mcp-dead@example.com","password":"PasswordX!123456","full_name":"T"}`))
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("register failed: %v %v", err, resp)
	}
	resp.Body.Close()
	client := mcp.NewClient(ts.URL, "mcp-dead@example.com", "PasswordX!123456", "")
	status, data, err := client.Do(context.Background(), "POST", "/api/v1/channels", nil, map[string]any{
		"platform": "FACEBOOK", "external_id": "fb-page-org-a-101", "name": "MCP Page", "category": "Brand", "access_token": "EAAB_fake_token_a",
	})
	if err != nil || status != http.StatusCreated {
		t.Fatalf("create channel: %d %v %s", status, err, data)
	}
	var ch map[string]any
	_ = json.Unmarshal(data, &ch)
	chID := ch["id"].(string)

	s := mcp.NewServer(client, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
		var out bytes.Buffer
		if err := s.Serve(context.Background(), bytes.NewReader(append(raw, '\n')), &out); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &m); err != nil {
			t.Fatalf("non-JSON on stdout: %q", out.String())
		}
		r := m["result"].(map[string]any)
		isErr, _ := r["isError"].(bool)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), isErr
	}
	expectToolError := func(name string, args map[string]any) {
		t.Helper()
		txt, isErr := call(name, args)
		if !isErr || !strings.Contains(txt, "422") || !strings.Contains(txt, f.dead) {
			t.Fatalf("%s with a deleted file must fail with 422 naming it, got isError=%v: %s", name, isErr, txt)
		}
	}

	expectToolError("create_post", map[string]any{"channel_id": chID, "content": "x", "media_type": "IMAGE", "media_urls": []string{f.dead}})
	expectToolError("bulk_create", map[string]any{"name": "b", "channel_ids": []string{chID}, "items": []map[string]any{
		{"content": "x", "media_type": "IMAGE", "media_urls": []string{f.dead}, "scheduled_at": future()}}})

	txt, isErr := call("create_post", map[string]any{"channel_id": chID, "content": "draft", "media_type": "NONE"})
	if isErr {
		t.Fatalf("create_post draft failed: %s", txt)
	}
	var created domain.Post
	if err := json.Unmarshal([]byte(txt), &created); err != nil || created.ID == "" {
		t.Fatalf("unexpected create_post output: %s", txt)
	}
	expectToolError("update_post", map[string]any{"id": created.ID, "media_type": "IMAGE", "media_urls": []string{f.dead}})
}

func TestCopyOfCleanedPostIs422(t *testing.T) {
	f := newDeadMediaFixture(t)
	orig, err := f.store.CreatePost(f.ctx, &domain.Post{ChannelID: f.channel, Content: "đã đăng", MediaType: domain.MediaTypeImage, MediaURLs: []string{f.live}, Status: domain.PostStatusScheduled, ScheduledAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.MarkPostPublished(f.ctx, orig.ID, domain.Publication{Run: orig.PublishRun, ExternalPostID: "fb_1", PublishedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	plan, err := f.store.LoadMediaCleanupPlan(f.ctx, orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	thumb := testBucket + "/" + domain.ThumbnailKey(orig.ID)
	if err := f.store.CommitMediaCleanup(f.ctx, orig.ID, plan.AllAssets(), []string{thumb}, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}

	// "Sao chép" re-posts the published post's content and media as a new post.
	rec := f.do(t, http.MethodGet, "/api/v1/posts/"+orig.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("get post: %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		Post domain.Post `json:"post"`
	}
	decode(t, rec, &detail)
	cleaned := detail.Post
	if cleaned.ID == "" {
		decode(t, rec, &cleaned)
	}
	if len(cleaned.MediaURLs) != 1 || cleaned.MediaURLs[0] != thumb || cleaned.MediaType != domain.MediaTypeImage {
		t.Fatalf("cleaned post = %+v, want thumbnail URL and media_type kept", cleaned)
	}
	urls, _ := json.Marshal(cleaned.MediaURLs)
	copyBody := fmt.Sprintf(`{"channel_id":"%s","content":%q,"media_type":"%s","media_urls":%s,"scheduled_at":"%s"}`, f.channel, cleaned.Content, cleaned.MediaType, urls, future())
	expect422(t, f.do(t, http.MethodPost, "/api/v1/posts", copyBody), thumb)
}
