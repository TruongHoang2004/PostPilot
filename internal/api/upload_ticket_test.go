package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
)

// fakeBucket keeps an object only when its whole body arrived, like S3 and R2.
type fakeBucket struct {
	mu        sync.Mutex
	objects   map[string][]byte
	puts      int
	putStatus int           // answer PUT with this status and store nothing
	hang      chan struct{} // PUT stores the object but never answers until closed
	stuck     chan struct{} // PUT never reads the body until closed
}

func (b *fakeBucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		b.mu.Lock()
		b.puts++
		b.mu.Unlock()
		if b.stuck != nil {
			<-b.stuck
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		if b.putStatus != 0 {
			w.WriteHeader(b.putStatus)
			return
		}
		b.mu.Lock()
		b.objects[r.URL.Path] = data
		b.mu.Unlock()
		if b.hang != nil {
			<-b.hang
		}
	case http.MethodDelete:
		b.mu.Lock()
		delete(b.objects, r.URL.Path)
		b.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}

func (b *fakeBucket) snapshot() (puts int, objects [][]byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, o := range b.objects {
		objects = append(objects, o)
	}
	return b.puts, objects
}

// assetStore records created media assets and can fail to create them.
type assetStore struct {
	database.Store
	mu     sync.Mutex
	assets []domain.MediaAsset
	err    error
}

func (s *assetStore) CreateMediaAsset(ctx context.Context, a *domain.MediaAsset) (*domain.MediaAsset, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	out, err := s.Store.CreateMediaAsset(ctx, a)
	if err == nil {
		s.assets = append(s.assets, *out)
	}
	return out, err
}

func (s *assetStore) created() []domain.MediaAsset {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.MediaAsset{}, s.assets...)
}

type uploadEnv struct {
	*connectorEnv
	srv    *Server
	bucket *fakeBucket
	store  *assetStore
}

func newUploadEnv(t *testing.T) *uploadEnv {
	t.Helper()
	srv, _, store := setupTestServer(t)
	spy := &assetStore{Store: store}
	srv.store = spy
	bucket := &fakeBucket{objects: map[string][]byte{}}
	s3 := httptest.NewServer(bucket)
	t.Cleanup(s3.Close)
	srv.s3 = storage.NewS3Service(s3.URL, "https://cdn.example.com", "us-east-1", "media", "AKIATEST", "secret-test")

	// Server-wide timeouts far shorter than the uploads below: the handler must extend them.
	ts := httptest.NewUnstartedServer(nil)
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = 500*time.Millisecond, 700*time.Millisecond
	srv.cfg.PublicAPIURL = "http://" + ts.Listener.Addr().String()
	ts.Config.Handler = srv.Handler()
	ts.Start()
	t.Cleanup(ts.Close)
	return &uploadEnv{connectorEnv: &connectorEnv{t: t, ts: ts, hc: ts.Client()}, srv: srv, bucket: bucket, store: spy}
}

type ticketReply struct {
	Ticket  string `json:"ticket"`
	URL     string `json:"upload_url"`
	Command string `json:"command"`
	Code    string `json:"code"`
}

func (e *uploadEnv) ticket(jwt, name string, size int64) (int, ticketReply) {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"file_name": name, "file_size_bytes": size})
	resp, out := e.postJSON("/api/v1/media/upload-tickets", string(body), map[string]string{"Authorization": "Bearer " + jwt})
	var tr ticketReply
	_ = json.Unmarshal([]byte(out), &tr)
	return resp.StatusCode, tr
}

func (e *uploadEnv) mustTicket(jwt, name string, size int64) string {
	e.t.Helper()
	status, tr := e.ticket(jwt, name, size)
	if status != 200 || !strings.HasPrefix(tr.Ticket, "upl_") {
		e.t.Fatalf("ticket: %d %+v", status, tr)
	}
	return tr.Ticket
}

func (e *uploadEnv) put(ticket string, body io.Reader) (int, map[string]any) {
	e.t.Helper()
	resp, out := e.do(http.MethodPut, ticketUploadPath, body, map[string]string{"Authorization": "Bearer " + ticket})
	var m map[string]any
	_ = json.Unmarshal([]byte(out), &m)
	return resp.StatusCode, m
}

func (e *uploadEnv) wantNothingSaved() {
	e.t.Helper()
	if _, objects := e.bucket.snapshot(); len(objects) != 0 {
		e.t.Errorf("%d object(s) left in storage", len(objects))
	}
	if a := e.store.created(); len(a) != 0 {
		e.t.Errorf("media assets created: %+v", a)
	}
}

func testVideo(size int) []byte {
	b := bytes.Repeat([]byte{7}, size)
	copy(b, "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")
	return b
}

// The path Claude takes: request_upload over MCP, the returned curl command, then create_post.
func TestTicketUploadWithRealCurl(t *testing.T) {
	curl, err := exec.LookPath("curl")
	if err != nil {
		t.Skip("curl is not installed")
	}
	e := newUploadEnv(t)
	jwt := e.register("up-curl@example.com")
	resp, body := e.postJSON("/api/v1/channels", `{"platform":"FACEBOOK","external_id":"fb-tenant-a-1","name":"P","category":"Brand","access_token":"tokenA"}`, map[string]string{"Authorization": "Bearer " + jwt})
	if resp.StatusCode != 201 {
		t.Fatalf("create channel: %d %s", resp.StatusCode, body)
	}
	var ch map[string]any
	_ = json.Unmarshal([]byte(body), &ch)

	access := e.accessToken(jwt)
	content := testVideo(3 << 20)
	file := filepath.Join(t.TempDir(), "2026-12-24 vấn tuệ [chốt].mp4")
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	_, m := e.mcp(access, toolCall(1, "request_upload", map[string]any{"file_name": `D:\Claude\` + filepath.Base(file), "file_size_bytes": len(content)}), nil)
	txt, isErr := toolText(t, m)
	var tr ticketReply
	if err := json.Unmarshal([]byte(txt), &tr); err != nil || isErr {
		t.Fatalf("request_upload: %s", txt)
	}
	// Slower than the server-wide timeouts, like a real uplink.
	cmd := strings.NewReplacer("curl.exe", `"`+curl+`" --limit-rate 1500K`, "FILE_PATH", file).Replace(tr.Command)
	start := time.Now()
	out, err := exec.Command("sh", "-c", cmd).CombinedOutput()
	if err != nil {
		t.Fatalf("curl: %v %s", err, out)
	}
	if d := time.Since(start); d < time.Second {
		t.Fatalf("upload took %s; too fast to prove the timeouts are extended", d)
	}
	var up map[string]any
	if err := json.Unmarshal(out, &up); err != nil || !strings.HasPrefix(up["public_url"].(string), "https://cdn.example.com/uploads/") {
		t.Fatalf("curl output: %s", out)
	}
	if _, objects := e.bucket.snapshot(); len(objects) != 1 || !bytes.Equal(objects[0], content) {
		t.Fatal("stored object differs from the file")
	}
	if a := e.store.created(); len(a) != 1 || a[0].ID != up["media_asset_id"] || a[0].FileName != filepath.Base(file) || a[0].MimeType != "video/mp4" || a[0].FileSizeBytes != int64(len(content)) {
		t.Fatalf("media asset: %+v", a)
	}
	_, m = e.mcp(access, toolCall(2, "create_post", map[string]any{"channel_id": ch["id"], "content": "Reel", "media_type": "REEL", "media_urls": []any{up["public_url"]}, "scheduled_at": time.Now().Add(time.Hour).Format(time.RFC3339)}), nil)
	if txt, isErr := toolText(t, m); isErr || !strings.Contains(txt, "SCHEDULED") {
		t.Fatalf("create_post: %s", txt)
	}

	// A refused ticket must reach the terminal as readable JSON, not only as a connection error.
	out, _ = exec.Command("sh", "-c", cmd).CombinedOutput()
	if !strings.Contains(string(out), `"code":"ticket_used"`) || !strings.Contains(string(out), "Call request_upload again") {
		t.Fatalf("reused ticket through curl: %s", out)
	}
}

// accessToken issues a connector access token for the user of a session JWT.
func (e *uploadEnv) accessToken(jwt string) string {
	e.t.Helper()
	_, body := e.do(http.MethodGet, "/api/v1/auth/me", nil, map[string]string{"Authorization": "Bearer " + jwt})
	var me struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	_ = json.Unmarshal([]byte(body), &me)
	orgs, err := e.store.ListUserOrganizations(context.Background(), me.User.ID)
	if err != nil || len(orgs) == 0 {
		e.t.Fatalf("organizations of %q: %v %s", me.User.ID, err, body)
	}
	tok := randomToken(32)
	if err := e.store.CreateOAuthToken(context.Background(), &domain.OAuthToken{Hash: hashToken(tok), Kind: domain.OAuthTokenAccess, ClientID: "c",
		UserID: me.User.ID, OrganizationID: orgs[0].ID, Resource: e.srv.cfg.PublicAPIURL + "/mcp", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		e.t.Fatal(err)
	}
	return tok
}

// a. Expired, used and unknown tickets are told apart, and none of them reaches storage.
func TestTicketUploadRefusesBadTickets(t *testing.T) {
	e := newUploadEnv(t)
	jwt := e.register("up-bad@example.com")
	content := testVideo(2000)
	refused := func(name, ticket, code string) {
		t.Helper()
		before, _ := e.bucket.snapshot()
		status, m := e.put(ticket, bytes.NewReader(content))
		if status != 401 || m["code"] != code || !strings.Contains(m["error"].(string), "Call request_upload again") {
			t.Errorf("%s: %d %v", name, status, m)
		}
		if after, _ := e.bucket.snapshot(); after != before {
			t.Errorf("%s: storage was contacted", name)
		}
	}
	refused("unknown", "upl_nope", "ticket_invalid")
	refused("missing", "", "ticket_invalid")
	refused("session JWT", jwt, "ticket_invalid")

	ticket := e.mustTicket(jwt, "a.mp4", int64(len(content)))
	stored, err := e.store.ConsumeUploadTicket(context.Background(), hashToken(ticket))
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(stored.ExpiresAt); left > 10*time.Minute || left < 9*time.Minute {
		t.Errorf("ticket lifetime: %s", left)
	}
	refused("used", ticket, "ticket_used")

	expired := *stored
	expired.Hash, expired.ExpiresAt = hashToken("upl_old"), time.Now().Add(-time.Second)
	if err := e.store.CreateUploadTicket(context.Background(), &expired); err != nil {
		t.Fatal(err)
	}
	refused("expired", "upl_old", "ticket_expired")
	e.wantNothingSaved()
}

// b. Of several simultaneous requests with one ticket, exactly one uploads.
func TestTicketUploadIsSingleUseUnderConcurrency(t *testing.T) {
	e := newUploadEnv(t)
	content := testVideo(5000)
	ticket := e.mustTicket(e.register("up-race@example.com"), "a.mp4", int64(len(content)))
	const n = 10
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			req, _ := http.NewRequest(http.MethodPut, e.ts.URL+ticketUploadPath, bytes.NewReader(content))
			req.Header.Set("Authorization", "Bearer "+ticket)
			if resp, err := e.hc.Do(req); err == nil {
				codes[i] = resp.StatusCode
				resp.Body.Close()
			}
		})
	}
	wg.Wait()
	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		} else if c != 401 {
			t.Errorf("unexpected status %d", c)
		}
	}
	if puts, objects := e.bucket.snapshot(); ok != 1 || puts != 1 || len(objects) != 1 || len(e.store.created()) != 1 {
		t.Fatalf("accepted %d, puts %d, objects %d", ok, puts, len(objects))
	}
}

// c. Files over the limit, or different from what was declared, are refused.
func TestTicketUploadEnforcesDeclaration(t *testing.T) {
	e := newUploadEnv(t)
	jwt := e.register("up-decl@example.com")
	for _, c := range []struct {
		name string
		size int64
		code string
	}{
		{"a.mp4", ticketUploadMaxBytes + 1, "file_too_large"}, {"a.mp4", 0, "invalid_size"}, {"a.mp4", -5, "invalid_size"},
		{"a.exe", 10, "unsupported_type"}, {"noext", 10, "unsupported_type"}, {"", 10, "invalid_file_name"},
		{strings.Repeat("a", 201) + ".mp4", 10, "invalid_file_name"},
	} {
		if status, tr := e.ticket(jwt, c.name, c.size); status < 400 || tr.Code != c.code || tr.Ticket != "" {
			t.Errorf("%q %d: %d %+v", c.name, c.size, status, tr)
		}
	}
	e.mustTicket(jwt, "max.mp4", ticketUploadMaxBytes) // the limit itself is allowed

	content := testVideo(200_000)
	unsized := func(b []byte) io.Reader { return io.MultiReader(bytes.NewReader(b)) } // sent chunked, no Content-Length
	for name, c := range map[string]struct {
		declared int64
		body     io.Reader
		code     string
	}{
		"larger":          {199_999, bytes.NewReader(content), "size_mismatch"},
		"smaller":         {200_001, bytes.NewReader(content), "size_mismatch"},
		"chunked larger":  {199_999, unsized(content), "size_mismatch"},
		"chunked smaller": {200_001, unsized(content), "size_mismatch"},
		"wrong type":      {200_000, bytes.NewReader(bytes.Repeat([]byte("secret text "), 20_000)[:200_000]), "type_mismatch"},
	} {
		if status, m := e.put(e.mustTicket(jwt, "a.mp4", c.declared), c.body); status < 400 || m["code"] != c.code {
			t.Errorf("%s: %d %v", name, status, m)
		}
	}
	e.wantNothingSaved()
	if status, m := e.put(e.mustTicket(jwt, "a.mp4", 200_000), unsized(content)); status != 200 {
		t.Errorf("exact size without Content-Length: %d %v", status, m)
	}
}

// d. A connection dropped halfway saves nothing and spends the ticket.
func TestTicketUploadDroppedConnection(t *testing.T) {
	e := newUploadEnv(t)
	content := testVideo(1 << 20)
	ticket := e.mustTicket(e.register("up-drop@example.com"), "a.mp4", int64(len(content)))
	conn, err := net.Dial("tcp", e.ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "PUT "+ticketUploadPath+" HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+ticket+"\r\nContent-Length: "+strconv.Itoa(len(content))+"\r\n\r\n")
	_, _ = conn.Write(content[:len(content)/2])
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if puts, _ := e.bucket.snapshot(); puts == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the file was not streamed to storage while it was arriving")
		}
	}
	conn.Close()
	if status, m := e.put(ticket, bytes.NewReader(content)); status != 401 || m["code"] != "ticket_used" {
		t.Errorf("ticket after a dropped upload: %d %v", status, m)
	}
	e.ts.Close() // waits for the dropped request to finish
	e.wantNothingSaved()
}

// e. Storage that fails, stops reading or never confirms is reported as storage_failed.
func TestTicketUploadStorageFailures(t *testing.T) {
	for name, setup := range map[string]func(*uploadEnv, chan struct{}){
		"error status":  func(e *uploadEnv, _ chan struct{}) { e.bucket.putStatus = 503 },
		"stops reading": func(e *uploadEnv, c chan struct{}) { e.bucket.stuck = c },
		"never confirms, but kept the object": func(e *uploadEnv, c chan struct{}) {
			e.bucket.hang = c
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newUploadEnv(t)
			e.srv.s3.StallTimeout, e.srv.s3.ConfirmTimeout = 200*time.Millisecond, 300*time.Millisecond
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			setup(e, release)
			content := testVideo(20 << 20) // more than socket buffers hold
			ticket := e.mustTicket(e.register("up-fail@example.com"), "a.mp4", int64(len(content)))
			start := time.Now()
			status, m := e.put(ticket, bytes.NewReader(content))
			if status != 502 || m["code"] != "storage_failed" || m["public_url"] != nil {
				t.Fatalf("%d %v", status, m)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("reported after %s", d)
			}
			e.wantNothingSaved()
		})
	}
}

// A slow uploader is not mistaken for stalled storage.
func TestTicketUploadSlowClientIsNotAStall(t *testing.T) {
	e := newUploadEnv(t)
	e.srv.s3.StallTimeout = 100 * time.Millisecond
	content := testVideo(3000)
	pr, pw := io.Pipe()
	go func() {
		for i := 0; i < len(content); i += 1000 {
			_, _ = pw.Write(content[i : i+1000])
			time.Sleep(300 * time.Millisecond)
		}
		pw.Close()
	}()
	if status, m := e.put(e.mustTicket(e.register("up-slow@example.com"), "a.mp4", 3000), pr); status != 200 {
		t.Fatalf("%d %v", status, m)
	}
}

// f. When the media asset cannot be saved, the stored object is deleted.
func TestTicketUploadDatabaseFailureRemovesObject(t *testing.T) {
	e := newUploadEnv(t)
	content := testVideo(4000)
	ticket := e.mustTicket(e.register("up-db@example.com"), "a.mp4", 4000)
	e.store.err = errors.New("database down")
	status, m := e.put(ticket, bytes.NewReader(content))
	if status != 500 || m["code"] != "metadata_failed" || m["public_url"] != nil {
		t.Fatalf("%d %v", status, m)
	}
	if puts, _ := e.bucket.snapshot(); puts != 1 {
		t.Fatalf("puts: %d", puts)
	}
	e.wantNothingSaved()
}

// g. The asset belongs to the ticket's workspace, and a ticket opens nothing else.
func TestTicketUploadWorkspaceAndScope(t *testing.T) {
	e := newUploadEnv(t)
	jwtA := e.register("up-a@example.com")
	e.register("up-b@example.com")
	content := testVideo(1000)
	ticket := e.mustTicket(jwtA, "a.mp4", 1000)
	userA, err := e.store.GetUserByEmail(context.Background(), "up-a@example.com")
	if err != nil {
		t.Fatal(err)
	}
	orgsA, _ := e.store.ListUserOrganizations(context.Background(), userA.ID)
	userB, _ := e.store.GetUserByEmail(context.Background(), "up-b@example.com")
	orgsB, _ := e.store.ListUserOrganizations(context.Background(), userB.ID)

	for _, path := range []string{"/api/v1/posts", "/api/v1/channels", "/api/v1/auth/me"} {
		if resp, _ := e.do(http.MethodGet, path, nil, map[string]string{"Authorization": "Bearer " + ticket}); resp.StatusCode != 401 {
			t.Errorf("ticket accepted on %s: %d", path, resp.StatusCode)
		}
	}
	if resp, _ := e.postJSON("/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string]string{"Authorization": "Bearer " + ticket}); resp.StatusCode != 401 {
		t.Errorf("ticket accepted on /mcp: %d", resp.StatusCode)
	}

	// Naming another workspace in the request changes nothing.
	resp, body := e.do(http.MethodPut, ticketUploadPath+"?org_id="+orgsB[0].ID, bytes.NewReader(content), map[string]string{"Authorization": "Bearer " + ticket, "X-Organization-Id": orgsB[0].ID})
	if resp.StatusCode != 200 {
		t.Fatalf("upload: %d %s", resp.StatusCode, body)
	}
	if a := e.store.created(); len(a) != 1 || a[0].OrganizationID != orgsA[0].ID {
		t.Fatalf("asset workspace: %+v, want %s", a, orgsA[0].ID)
	}
}
