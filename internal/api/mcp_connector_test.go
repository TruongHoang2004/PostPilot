package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

const (
	testIssuer   = "https://api.postpilot.test"
	testResource = testIssuer + "/mcp"
	claudeCB     = "https://claude.ai/api/mcp/auth_callback"
	testPassword = "PasswordX!123456"
)

type connectorEnv struct {
	t  *testing.T
	ts *httptest.Server
	hc *http.Client
}

func newConnectorEnv(t *testing.T) *connectorEnv {
	t.Helper()
	srv, _, _ := setupTestServer(t)
	srv.cfg.PublicAPIURL, srv.cfg.FrontendURL = testIssuer, "https://studio.test"
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	hc := ts.Client()
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &connectorEnv{t: t, ts: ts, hc: hc}
}

func (e *connectorEnv) do(method, path string, body io.Reader, headers map[string]string) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, body)
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := e.hc.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (e *connectorEnv) postForm(path string, v url.Values) (*http.Response, string) {
	return e.do(http.MethodPost, path, strings.NewReader(v.Encode()), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
}

func (e *connectorEnv) postJSON(path, body string, headers map[string]string) (*http.Response, string) {
	if headers == nil {
		headers = map[string]string{}
	}
	headers["Content-Type"] = "application/json"
	return e.do(http.MethodPost, path, strings.NewReader(body), headers)
}

// register creates an account through the REST API and returns its session JWT.
func (e *connectorEnv) register(email string) string {
	e.t.Helper()
	resp, body := e.postJSON("/api/v1/auth/register", `{"email":"`+email+`","password":"`+testPassword+`","full_name":"T"}`, nil)
	if resp.StatusCode != 201 {
		e.t.Fatalf("register %s: %d %s", email, resp.StatusCode, body)
	}
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	return out.Token
}

func (e *connectorEnv) registerClient() string {
	e.t.Helper()
	resp, body := e.postJSON("/oauth/register", `{"client_name":"Claude","redirect_uris":["`+claudeCB+`"],"grant_types":["authorization_code","refresh_token"],"token_endpoint_auth_method":"none"}`, nil)
	if resp.StatusCode != 201 {
		e.t.Fatalf("register client: %d %s", resp.StatusCode, body)
	}
	var out map[string]any
	_ = json.Unmarshal([]byte(body), &out)
	if out["token_endpoint_auth_method"] != "none" {
		e.t.Fatalf("public client expected: %s", body)
	}
	return out["client_id"].(string)
}

func pkcePair(seed string) (verifier, challenge string) {
	verifier = strings.Repeat(seed, 64)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeParams(clientID, challenge string) url.Values {
	return url.Values{
		"client_id": {clientID}, "redirect_uri": {claudeCB}, "response_type": {"code"},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {"st-123"},
		"resource": {testResource}, "scope": {"postpilot"},
	}
}

// login submits the sign-in form and returns the redirect Location.
func (e *connectorEnv) login(clientID, challenge, email, password string) (*http.Response, string) {
	v := authorizeParams(clientID, challenge)
	v.Set("email", email)
	v.Set("password", password)
	v.Set("action", "allow")
	return e.postForm("/oauth/authorize", v)
}

func codeFrom(t *testing.T, resp *http.Response) string {
	t.Helper()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected redirect, got %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || !strings.HasPrefix(loc.String(), claudeCB+"?") {
		t.Fatalf("redirect to unexpected location %q", resp.Header.Get("Location"))
	}
	q := loc.Query()
	if q.Get("state") != "st-123" || q.Get("iss") != testIssuer || q.Get("code") == "" {
		t.Fatalf("bad redirect params: %v", q)
	}
	return q.Get("code")
}

type tokenPair struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Type    string `json:"token_type"`
	Expires int    `json:"expires_in"`
	Error   string `json:"error"`
}

func (e *connectorEnv) exchange(clientID, code, verifier string) (int, tokenPair) {
	e.t.Helper()
	resp, body := e.postForm("/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {claudeCB},
		"client_id": {clientID}, "code_verifier": {verifier}, "resource": {testResource},
	})
	var tp tokenPair
	_ = json.Unmarshal([]byte(body), &tp)
	return resp.StatusCode, tp
}

func (e *connectorEnv) connect(email string) (clientID string, tp tokenPair) {
	e.t.Helper()
	clientID = e.registerClient()
	verifier, challenge := pkcePair("a")
	resp, _ := e.login(clientID, challenge, email, testPassword)
	status, tp := e.exchange(clientID, codeFrom(e.t, resp), verifier)
	if status != 200 || tp.Access == "" || tp.Refresh == "" || tp.Type != "Bearer" {
		e.t.Fatalf("token exchange failed: %d %+v", status, tp)
	}
	return clientID, tp
}

func (e *connectorEnv) mcp(token, msg string, extra map[string]string) (*http.Response, map[string]any) {
	e.t.Helper()
	h := map[string]string{"Authorization": "Bearer " + token, "Accept": "application/json, text/event-stream"}
	for k, v := range extra {
		h[k] = v
	}
	resp, body := e.postJSON("/mcp", msg, h)
	var m map[string]any
	if strings.TrimSpace(body) != "" {
		_ = json.Unmarshal([]byte(body), &m)
	}
	return resp, m
}

func toolCall(id int, name string, args any) string {
	a, _ := json.Marshal(args)
	return `{"jsonrpc":"2.0","id":` + itoa(id) + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + string(a) + `}}`
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func toolText(t *testing.T, m map[string]any) (string, bool) {
	t.Helper()
	r, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", m)
	}
	isErr, _ := r["isError"].(bool)
	return r["content"].([]any)[0].(map[string]any)["text"].(string), isErr
}

func TestConnectorDiscoveryAndUnauthenticated(t *testing.T) {
	e := newConnectorEnv(t)

	_, body := e.do(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", nil, nil)
	var prm map[string]any
	_ = json.Unmarshal([]byte(body), &prm)
	if prm["resource"] != testResource || prm["authorization_servers"].([]any)[0] != testIssuer {
		t.Fatalf("protected resource metadata: %s", body)
	}
	_, body = e.do(http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil)
	var asm map[string]any
	_ = json.Unmarshal([]byte(body), &asm)
	if asm["issuer"] != testIssuer || asm["registration_endpoint"] != testIssuer+"/oauth/register" ||
		asm["code_challenge_methods_supported"].([]any)[0] != "S256" {
		t.Fatalf("authorization server metadata: %s", body)
	}

	resp, _ := e.postJSON("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `resource_metadata="`+testIssuer+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("unauthenticated /mcp: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	resp, _ = e.postJSON("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string]string{"Authorization": "Bearer not-a-token"})
	if resp.StatusCode != 401 || !strings.Contains(resp.Header.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Fatalf("invalid token /mcp: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	// A REST session JWT is not an MCP access token.
	jwt := e.register("conn-jwt@example.com")
	if resp, _ := e.postJSON("/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, map[string]string{"Authorization": "Bearer " + jwt}); resp.StatusCode != 401 {
		t.Fatalf("REST JWT must not work on /mcp, got %d", resp.StatusCode)
	}
}

func TestConnectorDisabledWithoutPublicURL(t *testing.T) {
	_, handler, _ := setupTestServer(t)
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/oauth/register", "/mcp"} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, p, strings.NewReader("{}")))
		if rec.Code == 200 || rec.Code == 201 || strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata") {
			t.Errorf("%s should be off without PUBLIC_API_URL, got %d", p, rec.Code)
		}
	}
}

func TestConnectorRegistrationRejectsForeignRedirects(t *testing.T) {
	e := newConnectorEnv(t)
	for _, uri := range []string{"https://evil.example/cb", "http://claude.ai/api/mcp/auth_callback", "https://claude.ai/other", "http://localhost:8080/elsewhere", "javascript:alert(1)"} {
		resp, body := e.postJSON("/oauth/register", `{"redirect_uris":["`+uri+`"]}`, nil)
		if resp.StatusCode != 400 || !strings.Contains(body, "invalid_redirect_uri") {
			t.Errorf("%s: expected invalid_redirect_uri, got %d %s", uri, resp.StatusCode, body)
		}
	}
	if resp, _ := e.postJSON("/oauth/register", `{"redirect_uris":["http://127.0.0.1:53682/callback"]}`, nil); resp.StatusCode != 201 {
		t.Errorf("loopback callback (Claude Code) should be accepted, got %d", resp.StatusCode)
	}
}

func TestConnectorAuthorizeValidation(t *testing.T) {
	e := newConnectorEnv(t)
	e.register("conn-val@example.com")
	clientID := e.registerClient()
	_, challenge := pkcePair("b")

	resp, body := e.do(http.MethodGet, "/oauth/authorize?"+authorizeParams(clientID, challenge).Encode(), nil, nil)
	if resp.StatusCode != 200 || !strings.Contains(body, `name="password"`) || !strings.Contains(body, "claude.ai") {
		t.Fatalf("sign-in page: %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") ||
		!strings.Contains(resp.Header.Get("Content-Security-Policy"), "form-action 'self' https://claude.ai") {
		t.Errorf("missing page hardening headers: %v", resp.Header)
	}
	if !strings.Contains(body, "xem, tạo, duyệt, lên lịch, đăng và huỷ bài trên mọi kênh bạn có quyền") {
		t.Errorf("the page does not say what the client may do: %s", body)
	}
	for _, link := range []string{`Khi tiếp tục, bạn đồng ý với <a href="https://studio.test/terms"`, `<a href="https://studio.test/privacy"`} {
		if !strings.Contains(body, link) {
			t.Errorf("the page does not link to %s: %s", link, body)
		}
	}

	// Unknown or forged client, or unregistered redirect: error page, never a redirect.
	forged := clientID[:len(clientID)-3] + "AAA"
	if resp, _ := e.do(http.MethodGet, "/oauth/authorize?"+authorizeParams(forged, challenge).Encode(), nil, nil); resp.StatusCode != 400 || resp.Header.Get("Location") != "" {
		t.Errorf("forged client id: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	bad := authorizeParams("ppc_unknown", challenge)
	if resp, _ := e.do(http.MethodGet, "/oauth/authorize?"+bad.Encode(), nil, nil); resp.StatusCode != 400 || resp.Header.Get("Location") != "" {
		t.Errorf("unknown client: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	bad = authorizeParams(clientID, challenge)
	bad.Set("redirect_uri", "https://claude.com/api/mcp/auth_callback") // allowed in general, not registered for this client
	if resp, _ := e.do(http.MethodGet, "/oauth/authorize?"+bad.Encode(), nil, nil); resp.StatusCode != 400 || resp.Header.Get("Location") != "" {
		t.Errorf("unregistered redirect: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// Missing PKCE or wrong resource: OAuth error sent back to the client.
	for name, mutate := range map[string]func(url.Values){
		"no pkce":        func(v url.Values) { v.Del("code_challenge") },
		"plain pkce":     func(v url.Values) { v.Set("code_challenge_method", "plain") },
		"wrong resource": func(v url.Values) { v.Set("resource", "https://other.example/mcp") },
		"token response": func(v url.Values) { v.Set("response_type", "token") },
	} {
		v := authorizeParams(clientID, challenge)
		mutate(v)
		resp, _ := e.do(http.MethodGet, "/oauth/authorize?"+v.Encode(), nil, nil)
		if resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "error=") {
			t.Errorf("%s: expected error redirect, got %d %q", name, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	// Cancel → access_denied.
	v := authorizeParams(clientID, challenge)
	v.Set("action", "cancel")
	resp, _ = e.postForm("/oauth/authorize", v)
	if !strings.Contains(resp.Header.Get("Location"), "error=access_denied") {
		t.Errorf("cancel: %q", resp.Header.Get("Location"))
	}
	// Wrong password: page again, no code.
	resp, body = e.login(clientID, challenge, "conn-val@example.com", "wrong-password")
	if resp.StatusCode != 401 || resp.Header.Get("Location") != "" || !strings.Contains(body, "không đúng") {
		t.Errorf("wrong password: %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestConnectorLoginThrottled(t *testing.T) {
	e := newConnectorEnv(t)
	e.register("conn-throttle@example.com")
	clientID := e.registerClient()
	_, challenge := pkcePair("c")
	for i := 0; i < loginFailLimit; i++ {
		e.login(clientID, challenge, "conn-throttle@example.com", "nope")
	}
	resp, _ := e.login(clientID, challenge, "conn-throttle@example.com", testPassword)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after %d failures, got %d", loginFailLimit, resp.StatusCode)
	}
}

func TestConnectorTokenExchangeRules(t *testing.T) {
	e := newConnectorEnv(t)
	e.register("conn-tok@example.com")
	clientID := e.registerClient()
	otherClient := e.registerClient()
	verifier, challenge := pkcePair("d")

	// Wrong PKCE verifier burns the code.
	resp, _ := e.login(clientID, challenge, "conn-tok@example.com", testPassword)
	code := codeFrom(t, resp)
	if status, tp := e.exchange(clientID, code, strings.Repeat("x", 64)); status != 400 || tp.Error != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %+v", status, tp)
	}
	if status, _ := e.exchange(clientID, code, verifier); status != 400 {
		t.Fatalf("a code must be single-use even after a failed attempt, got %d", status)
	}
	// Code issued to one client cannot be redeemed by another.
	resp, _ = e.login(clientID, challenge, "conn-tok@example.com", testPassword)
	if status, _ := e.exchange(otherClient, codeFrom(t, resp), verifier); status != 400 {
		t.Fatalf("cross-client redemption must fail, got %d", status)
	}

	// Refresh rotation: the old refresh token dies, the new pair works.
	_, tp := e.connect("conn-tok@example.com")
	_, body := e.postForm("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tp.Refresh}, "client_id": {otherClient}})
	if !strings.Contains(body, "invalid_grant") {
		t.Fatalf("refresh with another client must fail: %s", body)
	}
	// That failed attempt consumed it; connect again for a clean pair.
	cid, tp := e.connect("conn-tok@example.com")
	resp, body = e.postForm("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tp.Refresh}, "client_id": {cid}})
	var fresh tokenPair
	_ = json.Unmarshal([]byte(body), &fresh)
	if resp.StatusCode != 200 || fresh.Access == "" || fresh.Refresh == tp.Refresh {
		t.Fatalf("refresh: %d %s", resp.StatusCode, body)
	}
	if _, body := e.postForm("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tp.Refresh}, "client_id": {cid}}); !strings.Contains(body, "invalid_grant") {
		t.Fatalf("reused refresh token must fail: %s", body)
	}
	if resp, _ := e.mcp(fresh.Access, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); resp.StatusCode != 200 {
		t.Fatalf("refreshed access token should work, got %d", resp.StatusCode)
	}
	if _, body := e.postForm("/oauth/token", url.Values{"grant_type": {"client_credentials"}, "client_id": {cid}}); !strings.Contains(body, "unsupported_grant_type") {
		t.Fatalf("client_credentials must be refused: %s", body)
	}
}

func TestConnectorMCPEndToEndWithTenantIsolation(t *testing.T) {
	e := newConnectorEnv(t)
	jwtA := e.register("conn-a@example.com")
	e.register("conn-b@example.com")

	// Org A gets a channel through the REST API (channel setup is not an MCP tool).
	resp, body := e.postJSON("/api/v1/channels", `{"platform":"FACEBOOK","external_id":"fb-tenant-a-1","name":"A Page","category":"Brand","access_token":"tokenA"}`,
		map[string]string{"Authorization": "Bearer " + jwtA})
	if resp.StatusCode != 201 {
		t.Fatalf("create channel: %d %s", resp.StatusCode, body)
	}
	var ch map[string]any
	_ = json.Unmarshal([]byte(body), &ch)

	_, tokA := e.connect("conn-a@example.com")
	_, tokB := e.connect("conn-b@example.com")

	// 2025-era handshake.
	resp, m := e.mcp(tokA.Access, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"claude","version":"1"}}}`, nil)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Mcp-Session-Id") != "" {
		t.Fatalf("initialize: %d %v", resp.StatusCode, resp.Header)
	}
	if v := m["result"].(map[string]any)["protocolVersion"]; v != "2025-11-25" {
		t.Fatalf("protocol version: %v", v)
	}
	hv := map[string]string{"MCP-Protocol-Version": "2025-11-25"}
	if resp, _ := e.mcp(tokA.Access, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, hv); resp.StatusCode != 202 {
		t.Fatalf("notification: %d", resp.StatusCode)
	}
	// Newer, sessionless revision: bare 400 so the client falls back to initialize.
	resp, m = e.mcp(tokA.Access, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "2026-07-28"})
	if resp.StatusCode != 400 || m != nil {
		t.Fatalf("unsupported version: %d %v", resp.StatusCode, m)
	}
	if resp, _ := e.do(http.MethodGet, "/mcp", nil, map[string]string{"Authorization": "Bearer " + tokA.Access}); resp.StatusCode != 405 {
		t.Fatalf("GET /mcp: %d", resp.StatusCode)
	}
	if resp, _ := e.mcp(tokA.Access, `[{"jsonrpc":"2.0","id":3,"method":"ping"}]`, hv); resp.StatusCode != 400 {
		t.Fatalf("batch: %d", resp.StatusCode)
	}
	if resp, _ := e.mcp(tokA.Access, `{"jsonrpc":"2.0","id":3,"method":"ping"}`, map[string]string{"Origin": "https://evil.example"}); resp.StatusCode != 403 {
		t.Fatalf("foreign origin: %d", resp.StatusCode)
	}

	// Tools carry annotations; upload_media (local disk) is not offered remotely.
	_, m = e.mcp(tokA.Access, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, hv)
	tools := map[string]map[string]any{}
	for _, x := range m["result"].(map[string]any)["tools"].([]any) {
		tm := x.(map[string]any)
		tools[tm["name"].(string)] = tm
	}
	if _, ok := tools["upload_media"]; ok {
		t.Error("upload_media must not be exposed remotely")
	}
	if a := tools["list_posts"]["annotations"].(map[string]any); a["readOnlyHint"] != true {
		t.Errorf("list_posts annotations: %v", a)
	}
	if a := tools["publish_now"]["annotations"].(map[string]any); a["destructiveHint"] != true || a["readOnlyHint"] != false {
		t.Errorf("publish_now annotations: %v", a)
	}

	// Tool calls run as the token's user in the token's organization.
	_, m = e.mcp(tokA.Access, toolCall(5, "create_post", map[string]any{"channel_id": ch["id"], "content": "Remote secret A", "media_type": "NONE"}), hv)
	if txt, isErr := toolText(t, m); isErr {
		t.Fatalf("create_post: %s", txt)
	}
	_, m = e.mcp(tokA.Access, toolCall(6, "list_posts", map[string]any{"status": "ALL"}), hv)
	if txt, _ := toolText(t, m); !strings.Contains(txt, "Remote secret A") {
		t.Fatalf("org A should see its post: %s", txt)
	}
	_, m = e.mcp(tokA.Access, toolCall(7, "publish_now", map[string]any{"id": "x"}), hv)
	if _, isErr := toolText(t, m); !isErr {
		t.Fatal("publish_now without confirm must be refused remotely too")
	}
	for i, name := range []string{"list_posts", "list_channels"} {
		_, m = e.mcp(tokB.Access, toolCall(8+i, name, map[string]any{"status": "ALL"}), hv)
		if txt, _ := toolText(t, m); strings.Contains(txt, "Remote secret A") || strings.Contains(txt, "A Page") || strings.Contains(txt, "tokenA") {
			t.Fatalf("tenant leak through %s: %s", name, txt)
		}
	}
}

func TestConnectorMultiWorkspaceChoice(t *testing.T) {
	e := newConnectorEnv(t)
	jwt := e.register("conn-multi@example.com")
	resp, body := e.postJSON("/api/v1/organizations", `{"name":"Second Shop"}`, map[string]string{"Authorization": "Bearer " + jwt})
	if resp.StatusCode != 201 {
		t.Fatalf("create org: %d %s", resp.StatusCode, body)
	}
	var org map[string]any
	_ = json.Unmarshal([]byte(body), &org)
	secondID, _ := org["id"].(string)
	if secondID == "" {
		if o, ok := org["organization"].(map[string]any); ok {
			secondID, _ = o["id"].(string)
		}
	}

	clientID := e.registerClient()
	verifier, challenge := pkcePair("e")
	resp, body = e.login(clientID, challenge, "conn-multi@example.com", testPassword)
	if resp.StatusCode != 200 || !strings.Contains(body, "Second Shop") {
		t.Fatalf("expected workspace choice page, got %d", resp.StatusCode)
	}
	ticket := regexp.MustCompile(`name="ticket" value="([^"]+)"`).FindStringSubmatch(body)
	if len(ticket) != 2 {
		t.Fatal("no ticket on workspace page")
	}
	choose := func(tk, orgID, chal string) *http.Response {
		v := authorizeParams(clientID, chal)
		v.Set("ticket", tk)
		v.Set("org_id", orgID)
		v.Set("action", "allow")
		r, _ := e.postForm("/oauth/authorize", v)
		return r
	}
	// A ticket is bound to the PKCE challenge and cannot be tampered with.
	_, otherChallenge := pkcePair("f")
	if r := choose(ticket[1], secondID, otherChallenge); r.StatusCode == http.StatusFound {
		t.Fatal("ticket replayed with another challenge")
	}
	if r := choose(strings.Replace(ticket[1], ".", ".9", 1), secondID, challenge); r.StatusCode == http.StatusFound {
		t.Fatal("tampered ticket accepted")
	}
	if r := choose(ticket[1], "00000000-0000-0000-0000-000000000000", challenge); r.StatusCode == http.StatusFound {
		t.Fatal("organization the user is not in accepted")
	}
	status, tp := e.exchange(clientID, codeFrom(t, choose(ticket[1], secondID, challenge)), verifier)
	if status != 200 {
		t.Fatalf("exchange: %d %+v", status, tp)
	}
	_, m := e.mcp(tp.Access, toolCall(1, "get_stats", map[string]any{}), map[string]string{"MCP-Protocol-Version": "2025-06-18"})
	if txt, isErr := toolText(t, m); isErr {
		t.Fatalf("get_stats in chosen workspace: %s", txt)
	}
}

func TestConnectorTokensCanBeRevoked(t *testing.T) {
	e := newConnectorEnv(t)
	jwt := e.register("conn-revoke@example.com")
	cid, tp := e.connect("conn-revoke@example.com")
	if resp, _ := e.mcp(tp.Access, `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); resp.StatusCode != 200 {
		t.Fatalf("before revoke: %d", resp.StatusCode)
	}
	resp, body := e.do(http.MethodDelete, "/api/v1/auth/connector-tokens", nil, map[string]string{"Authorization": "Bearer " + jwt})
	if resp.StatusCode != 200 || !strings.Contains(body, `"revoked_tokens":2`) {
		t.Fatalf("revoke: %d %s", resp.StatusCode, body)
	}
	if resp, _ := e.mcp(tp.Access, `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil); resp.StatusCode != 401 {
		t.Fatalf("revoked access token still accepted: %d", resp.StatusCode)
	}
	if _, body := e.postForm("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tp.Refresh}, "client_id": {cid}}); !strings.Contains(body, "invalid_grant") {
		t.Fatalf("revoked refresh token still accepted: %s", body)
	}
	// The trailing-slash URL reaches the connector too (401 with discovery, not a bare REST 401).
	if resp, _ := e.postJSON("/mcp/", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil); !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata") {
		t.Fatalf("/mcp/ not routed to the connector: %d", resp.StatusCode)
	}
}
