package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/mcp"
)

// TestMCPServerAgainstRealAPI drives the MCP stdio loop against the real handler stack
// (in-memory store) and checks that a tool session only ever sees its own organization.
func TestMCPServerAgainstRealAPI(t *testing.T) {
	srv, handler, _ := setupTestServer(t)
	_ = srv
	ts := httptest.NewServer(handler)
	defer ts.Close()

	register := func(email string) {
		body := `{"email":"` + email + `","password":"PasswordX!123456","full_name":"T"}`
		resp, err := ts.Client().Post(ts.URL+"/api/v1/auth/register", "application/json", strings.NewReader(body))
		if err != nil || resp.StatusCode != 201 {
			t.Fatalf("register %s failed: %v %v", email, err, resp)
		}
		resp.Body.Close()
	}
	register("mcp-a@example.com")
	register("mcp-b@example.com")

	run := func(email string, lines ...string) []map[string]any {
		client := mcp.NewClient(ts.URL, email, "PasswordX!123456", "")
		s := mcp.NewServer(client, false, slog.New(slog.NewTextHandler(io.Discard, nil)))
		var out bytes.Buffer
		if err := s.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
			t.Fatal(err)
		}
		var res []map[string]any
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("non-JSON on stdout: %q", l)
			}
			res = append(res, m)
		}
		return res
	}
	text := func(m map[string]any) (string, bool) {
		r := m["result"].(map[string]any)
		isErr, _ := r["isError"].(bool)
		return r["content"].([]any)[0].(map[string]any)["text"].(string), isErr
	}

	// Org A creates a channel through the API, then a draft post through MCP.
	// (Channel upsert is an admin REST action, not an MCP tool.)
	loginA := mcp.NewClient(ts.URL, "mcp-a@example.com", "PasswordX!123456", "")
	status, data, err := loginA.Do(context.Background(), "POST", "/api/v1/channels", nil, map[string]any{
		"platform": "FACEBOOK", "external_id": "fb-page-org-a-101", "name": "A Page", "category": "Brand", "access_token": "EAAB_fake_token_a",
	})
	if err != nil || status != 201 {
		t.Fatalf("create channel: %d %v %s", status, err, data)
	}
	var ch map[string]any
	_ = json.Unmarshal(data, &ch)
	chID := ch["id"].(string)

	res := run("mcp-a@example.com",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_post","arguments":{"channel_id":"`+chID+`","content":"MCP secret A","media_type":"NONE"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_posts","arguments":{"status":"ALL"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"list_channels","arguments":{}}}`,
	)
	if txt, isErr := text(res[0]); isErr {
		t.Fatalf("create_post failed: %s", txt)
	}
	if txt, _ := text(res[1]); !strings.Contains(txt, "MCP secret A") {
		t.Errorf("org A should see its post: %s", txt)
	}
	if txt, _ := text(res[2]); strings.Contains(txt, "EAAB_fake_token_a") {
		t.Errorf("channel listing leaked the access token: %s", txt)
	}

	// Org B, same tools, must see nothing of A.
	resB := run("mcp-b@example.com",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_posts","arguments":{"status":"ALL"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_channels","arguments":{}}}`,
	)
	for i, m := range resB {
		txt, _ := text(m)
		if strings.Contains(txt, "MCP secret A") || strings.Contains(txt, "A Page") {
			t.Errorf("tenant leak in reply %d: %s", i, txt)
		}
	}
}
