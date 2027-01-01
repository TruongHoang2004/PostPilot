package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type fakeAPI struct {
	srv        *httptest.Server
	logins     atomic.Int32
	posts      atomic.Int32 // POST /api/v1/posts calls
	publishes  atomic.Int32
	lastBody   atomic.Value // map[string]any
	lastPath   atomic.Value // string
	lastOrg    atomic.Value // string
	rejectOnce atomic.Bool  // answer 401 once to force a re-login
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		n := f.logins.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"token":         "tok-" + string(rune('0'+n)),
			"organizations": []map[string]any{{"id": "org-1"}},
		})
	})
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		if f.rejectOnce.CompareAndSwap(true, false) {
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer tok-") {
			http.Error(w, `{"error":"no auth"}`, http.StatusUnauthorized)
			return
		}
		f.lastPath.Store(r.URL.RequestURI())
		f.lastOrg.Store(r.Header.Get("X-Organization-Id"))
		if r.Body != nil {
			var m map[string]any
			if json.NewDecoder(r.Body).Decode(&m) == nil {
				f.lastBody.Store(m)
			}
		}
		switch {
		case r.URL.Path == "/api/v1/posts" && r.Method == http.MethodPost:
			f.posts.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"p1"}`))
		case strings.HasSuffix(r.URL.Path, "/publish-now"):
			f.publishes.Add(1)
			_, _ = w.Write([]byte(`{"status":"PUBLISHED"}`))
		case r.URL.Path == "/api/v1/posts/missing":
			http.Error(w, `{"error":"post not found"}`, http.StatusNotFound)
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func exchange(t *testing.T, f *fakeAPI, readOnly bool, lines ...string) []map[string]any {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(NewClient(f.srv.URL, "a@b.c", "pw", ""), readOnly, logger)
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("serve: %v", err)
	}
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("stdout line is not JSON (%q): %v", l, err)
		}
		res = append(res, m)
	}
	return res
}

func call(id int, name, args string) string {
	return `{"jsonrpc":"2.0","id":` + string(rune('0'+id)) + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`
}

func resultText(t *testing.T, m map[string]any) (string, bool) {
	t.Helper()
	r, _ := m["result"].(map[string]any)
	c, _ := r["content"].([]any)
	if len(c) == 0 {
		t.Fatalf("no content in %v", m)
	}
	isErr, _ := r["isError"].(bool)
	return c[0].(map[string]any)["text"].(string), isErr
}

func TestInitializeListPingAndNotifications(t *testing.T) {
	f := newFakeAPI(t)
	res := exchange(t, f, false,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"nope"}`,
		`not json`,
	)
	if len(res) != 5 { // notification gets no reply
		t.Fatalf("expected 5 replies, got %d: %v", len(res), res)
	}
	if v := res[0]["result"].(map[string]any)["protocolVersion"]; v != "2025-03-26" {
		t.Errorf("protocol version not negotiated: %v", v)
	}
	tools := res[2]["result"].(map[string]any)["tools"].([]any)
	if len(tools) < 15 {
		t.Errorf("expected full tool list, got %d", len(tools))
	}
	for _, x := range tools {
		tm := x.(map[string]any)
		if tm["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %v has no object schema", tm["name"])
		}
	}
	if code := res[3]["error"].(map[string]any)["code"].(float64); code != codeMethodNotFound {
		t.Errorf("unknown method code = %v", code)
	}
	if code := res[4]["error"].(map[string]any)["code"].(float64); code != codeParse {
		t.Errorf("parse error code = %v", code)
	}
}

func TestReadOnlyHidesWriteTools(t *testing.T) {
	f := newFakeAPI(t)
	res := exchange(t, f, true,
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		call(2, "create_post", `{"channel_id":"c","content":"x"}`),
	)
	for _, x := range res[0]["result"].(map[string]any)["tools"].([]any) {
		switch name := x.(map[string]any)["name"].(string); name {
		case "create_post", "publish_now", "cancel_post", "bulk_create", "review_post":
			t.Errorf("write tool %s exposed in read-only mode", name)
		}
	}
	if res[1]["error"] == nil {
		t.Error("calling a hidden write tool must fail")
	}
	if f.posts.Load() != 0 {
		t.Error("write reached the API in read-only mode")
	}
}

func TestPublishNowRequiresConfirm(t *testing.T) {
	f := newFakeAPI(t)
	res := exchange(t, f, false,
		call(1, "publish_now", `{"id":"p1"}`),
		call(2, "publish_now", `{"id":"p1","confirm":false}`),
		call(3, "publish_now", `{"id":"p1","confirm":true,"sync":true}`),
	)
	for i := 0; i < 2; i++ {
		if _, isErr := resultText(t, res[i]); !isErr {
			t.Errorf("call %d without confirm must be an error", i+1)
		}
	}
	if _, isErr := resultText(t, res[2]); isErr {
		t.Error("confirmed publish should succeed")
	}
	if f.publishes.Load() != 1 {
		t.Errorf("expected exactly 1 publish to reach the API, got %d", f.publishes.Load())
	}
	if p, _ := f.lastPath.Load().(string); p != "/api/v1/posts/p1/publish-now?sync=true" {
		t.Errorf("unexpected path %q", p)
	}
}

func TestCreatePostNeverPublishesImmediately(t *testing.T) {
	f := newFakeAPI(t)
	res := exchange(t, f, false, call(1, "create_post",
		`{"channel_id":"c1","content":"hi","media_type":"NONE","scheduled_at":"2026-12-24T09:00:00+07:00","publish_now":true,"bogus":1}`))
	if _, isErr := resultText(t, res[0]); isErr {
		t.Fatalf("unexpected error: %v", res[0])
	}
	body, _ := f.lastBody.Load().(map[string]any)
	if _, ok := body["publish_now"]; ok {
		t.Error("publish_now leaked into create_post body")
	}
	if _, ok := body["bogus"]; ok {
		t.Error("unknown argument forwarded")
	}
	if body["content"] != "hi" || body["channel_id"] != "c1" {
		t.Errorf("body not forwarded: %v", body)
	}
	if org, _ := f.lastOrg.Load().(string); org != "org-1" {
		t.Errorf("X-Organization-Id = %q, want org-1", org)
	}
}

func TestAPIErrorsBecomeToolErrorsAndPathIsEscaped(t *testing.T) {
	f := newFakeAPI(t)
	res := exchange(t, f, false,
		call(1, "get_post", `{"id":"missing"}`),
		call(2, "get_post", `{}`),
		call(3, "get_post", `{"id":"a/b?c"}`),
	)
	if text, isErr := resultText(t, res[0]); !isErr || !strings.Contains(text, "404") {
		t.Errorf("want 404 tool error, got %q (isErr=%v)", text, isErr)
	}
	if _, isErr := resultText(t, res[1]); !isErr {
		t.Error("missing required id must be an error")
	}
	if p, _ := f.lastPath.Load().(string); p != "/api/v1/posts/a%2Fb%3Fc" {
		t.Errorf("path param not escaped: %q", p)
	}
}

func TestReloginOn401(t *testing.T) {
	f := newFakeAPI(t)
	f.rejectOnce.Store(true)
	res := exchange(t, f, false, call(1, "list_channels", `{}`))
	if text, isErr := resultText(t, res[0]); isErr {
		t.Fatalf("expected success after re-login, got %q", text)
	}
	if n := f.logins.Load(); n != 2 {
		t.Errorf("logins = %d, want 2", n)
	}
}

func TestLoginFailureDoesNotLeakCredentials(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid email or password"}`, http.StatusUnauthorized)
	}))
	defer bad.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(NewClient(bad.URL, "a@b.c", "s3cret-pw", ""), false, logger)
	var out bytes.Buffer
	_ = srv.Serve(context.Background(), strings.NewReader(call(1, "list_channels", `{}`)+"\n"), &out)
	if strings.Contains(out.String(), "s3cret-pw") {
		t.Error("password leaked in output")
	}
	if !strings.Contains(out.String(), `"isError":true`) {
		t.Errorf("expected tool error, got %s", out.String())
	}
}

// An assistant that reads a waiting post as failed would create it again.
func TestToolsExplainWaitingPosts(t *testing.T) {
	explained := 0
	for _, tool := range allTools() {
		switch tool.Name {
		case "list_posts", "create_post", "update_post", "publish_now":
			explained++
			if !strings.Contains(tool.Description, "waiting_until") {
				t.Errorf("%s does not name waiting_until", tool.Name)
			}
		}
	}
	if explained != 4 {
		t.Errorf("found %d of 4 tools", explained)
	}
}

// An assistant has to know that a person posts the video on TikTok, and that such a post can still be cancelled.
func TestToolsExplainTikTok(t *testing.T) {
	words := map[string][]string{
		"list_posts":  {"publication_state=HANDED_OVER", "TikTok inbox", "tell the user"},
		"cancel_post": {"except a TikTok post in AWAITING_PLATFORM", "a video stays in the TikTok inbox"},
	}
	for _, tool := range allTools() {
		for _, w := range words[tool.Name] {
			if !strings.Contains(tool.Description, w) {
				t.Errorf("%s does not say %q", tool.Name, w)
			}
		}
		delete(words, tool.Name)
	}
	if len(words) != 0 {
		t.Errorf("no tools %v", words)
	}
}

// Options of single platforms pass through every tool that writes the content of posts, and every one of these tools
// tells its client to ask the user.
func TestToolsPassPlatformOptions(t *testing.T) {
	const options = `{"YOUTUBE":{"title":"T","made_for_kids":false}}`
	for name, c := range map[string]struct {
		args string
		at   func(body map[string]any) any
	}{
		"create_post":         {`{"channel_id":"c1","content":"hi","platform_options":` + options + `}`, func(b map[string]any) any { return b["platform_options"] }},
		"update_post":         {`{"id":"p1","platform_options":` + options + `}`, func(b map[string]any) any { return b["platform_options"] }},
		"submit_for_approval": {`{"id":"p1","platform_options":` + options + `}`, func(b map[string]any) any { return b["platform_options"] }},
		"bulk_preview":        {`{"channel_id":"c1","items":[{"content":"hi","platform_options":` + options + `}]}`, func(b map[string]any) any { return b["items"].([]any)[0].(map[string]any)["platform_options"] }},
		"bulk_create":         {`{"channel_id":"c1","items":[{"content":"hi","platform_options":` + options + `}]}`, func(b map[string]any) any { return b["items"].([]any)[0].(map[string]any)["platform_options"] }},
	} {
		f := newFakeAPI(t)
		if text, isErr := resultText(t, exchange(t, f, false, call(1, name, c.args))[0]); isErr {
			t.Errorf("%s: %s", name, text)
			continue
		}
		body, _ := f.lastBody.Load().(map[string]any)
		var want any
		if err := json.Unmarshal([]byte(options), &want); err != nil {
			t.Fatal(err)
		}
		if got := c.at(body); !reflect.DeepEqual(got, want) {
			t.Errorf("%s sent %v, want %v", name, got, want)
		}
		found := false
		for _, tool := range allTools() {
			if schema, _ := json.Marshal(tool.props); tool.Name == name {
				found = true
				for _, words := range []string{`"platform_options"`, "ASK THE USER", "title (one line, max 100 characters)", "privacy (public, unlisted or private)", "made_for_kids (true or false", "synthetic_media (true if"} {
					found = found && strings.Contains(string(schema), words)
				}
			}
		}
		if !found {
			t.Errorf("%s does not explain platform_options", name)
		}
	}
}
