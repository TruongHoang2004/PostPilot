package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/mcp"
)

// Remote MCP endpoint (Streamable HTTP, 2025-era revisions, stateless, JSON responses only).
// Each tool call runs in-process against the REST API handler with a short-lived token for the
// OAuth grant's user and organization, so tenant isolation and RBAC are the REST API's own.

const (
	mcpMaxBody     = 1 << 20
	internalJWTTTL = 5 * time.Minute
	internalAPIURL = "http://postpilot.internal"
)

// allowedOrigins are browser origins allowed to call /mcp (Claude's web app and the API itself).
func (c *connector) originAllowed(origin string) bool {
	if origin == "" {
		return true // server-to-server (Claude connects from Anthropic's cloud)
	}
	switch origin {
	case "https://claude.ai", "https://claude.com", c.issuer:
		return true
	}
	return false
}

func (c *connector) unauthorized(w http.ResponseWriter, invalid bool) {
	v := `Bearer resource_metadata="` + c.resourceMetadataURL() + `", scope="` + oauthScope + `"`
	if invalid {
		v += `, error="invalid_token", error_description="token is invalid or expired"`
	}
	w.Header().Set("WWW-Authenticate", v)
	writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
}

func (c *connector) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		// No server-initiated stream and no sessions in this server.
		w.Header().Set("Allow", "POST")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if !c.originAllowed(r.Header.Get("Origin")) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "origin not allowed"})
		return
	}
	ctx := r.Context()
	tok, err := c.authenticate(ctx, r)
	if err != nil {
		if !errors.Is(err, errNoToken) && !errors.Is(err, database.ErrOAuthNotFound) {
			c.s.logger.Error("mcp token lookup failed", "error", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "try again later"})
			return
		}
		c.unauthorized(w, !errors.Is(err, errNoToken))
		return
	}
	// An unsupported (e.g. newer, sessionless) revision gets a bare 400 so dual-era clients fall back
	// to the initialize handshake. Absent header means 2025-03-26.
	if v := r.Header.Get("MCP-Protocol-Version"); v != "" && !mcp.SupportsProtocol(v) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, mcpMaxBody))
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "request body too large"})
		return
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 || body[0] != '{' {
		// Batches are not part of the 2025-06-18+ transport; empty bodies are invalid.
		writeJSON(w, http.StatusBadRequest, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32600, "message": "body must be a single JSON-RPC message"}})
		return
	}
	var probe struct {
		Method string          `json:"method"`
		ID     json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(body, &probe); err == nil && probe.Method == "" && len(probe.ID) > 0 {
		w.WriteHeader(http.StatusAccepted) // a JSON-RPC response from the client: nothing to do
		return
	}

	user, err := c.s.store.GetUserByID(ctx, tok.UserID)
	if err != nil || user == nil || !user.IsActive {
		c.unauthorized(w, true)
		return
	}
	jwt, err := crypto.SignJWT(crypto.JWTClaims{
		UserID: user.ID, Email: user.Email, OrganizationID: tok.OrganizationID,
		Exp: time.Now().Add(internalJWTTTL).Unix(), Iat: time.Now().Unix(),
	}, c.s.cfg.APIAdminKey)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
		return
	}
	client := mcp.NewTokenClient(internalAPIURL, jwt, tok.OrganizationID, handlerTransport{h: c.api})
	srv := mcp.NewServerWithOptions(client, mcp.Options{UploadTickets: true}, c.s.logger)
	out, ok := srv.HandleMessage(ctx, body)
	if !ok {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// handlerTransport sends requests straight into an http.Handler, without a network hop.
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u, err := url.Parse(req.URL.String())
	if err != nil {
		return nil, err
	}
	in := req.Clone(req.Context())
	in.URL = u
	in.RequestURI = u.RequestURI()
	in.RemoteAddr = "127.0.0.1:0"
	if in.Body == nil {
		in.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, in)
	if req.Body != nil {
		_ = req.Body.Close()
	}
	return rec.Result(), nil
}
