package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"sync"
	"time"
)

const maxResponseBytes = 128 << 10 // Claude accepts about 150k characters per tool result

// Client talks to the PostPilot REST API as one user, logging in with email/password and
// caching the JWT. It never logs credentials or tokens.
type Client struct {
	baseURL  string
	email    string
	password string
	orgID    string
	hc       *http.Client
	upload   *http.Client // no short overall timeout: media files can be large
	static   bool         // token given by the caller: never log in, a 401 is final

	mu    sync.Mutex
	token string
}

// NewClient builds a client. orgID is optional; when empty the first organization returned
// by login is used.
func NewClient(baseURL, email, password, orgID string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		email:    email,
		password: password,
		orgID:    orgID,
		hc:       &http.Client{Timeout: 60 * time.Second},
		upload:   &http.Client{Timeout: 30 * time.Minute},
	}
}

// NewTokenClient builds a client that acts with an already issued API token for orgID, sending
// requests through rt (e.g. straight into the API handler, in-process). It never logs in.
func NewTokenClient(baseURL, token, orgID string, rt http.RoundTripper) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		orgID:   orgID,
		token:   token,
		static:  true,
		hc:      &http.Client{Timeout: 60 * time.Second, Transport: rt, CheckRedirect: noRedirect},
		upload:  &http.Client{Timeout: 30 * time.Minute, Transport: rt, CheckRedirect: noRedirect},
	}
}

// noRedirect stops the client from following redirects (e.g. a path-cleaning 301) with its token.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (c *Client) login(ctx context.Context) error {
	if c.static {
		return errors.New("session expired; reconnect PostPilot")
	}
	body, _ := json.Marshal(map[string]string{"email": c.email, "password": c.password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/api/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("login request failed: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login failed: HTTP %d (check POSTPILOT_EMAIL / POSTPILOT_PASSWORD)", resp.StatusCode)
	}
	var out struct {
		Token         string `json:"token"`
		Organizations []struct {
			ID string `json:"id"`
		} `json:"organizations"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Token == "" {
		return errors.New("login response did not contain a token")
	}
	c.token = out.Token
	if c.orgID == "" && len(out.Organizations) > 0 {
		c.orgID = out.Organizations[0].ID
	}
	return nil
}

// Do sends an authenticated request and returns the status code and (size-capped) body.
// On 401 it logs in again once and retries.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, body any) (int, []byte, error) {
	var payload []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		payload = b
	}
	return c.withAuth(ctx, func(token, orgID string) (int, []byte, error) {
		return c.send(ctx, method, path, query, payload, token, orgID)
	})
}

// withAuth runs call with a valid token, logging in first if needed and once more after a 401.
func (c *Client) withAuth(ctx context.Context, call func(token, orgID string) (int, []byte, error)) (int, []byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		if c.token == "" {
			if err := c.login(ctx); err != nil {
				c.mu.Unlock()
				return 0, nil, err
			}
		}
		token, orgID := c.token, c.orgID
		c.mu.Unlock()

		status, data, err := call(token, orgID)
		if err != nil {
			return 0, nil, err
		}
		if status == http.StatusUnauthorized && attempt == 0 && !c.static {
			c.mu.Lock()
			if c.token == token { // nobody refreshed it meanwhile
				c.token = ""
			}
			c.mu.Unlock()
			continue
		}
		return status, data, nil
	}
	return 0, nil, errors.New("unauthorized after re-login")
}

// UploadFile streams a file as multipart/form-data (field "file") to path. open is called once
// per attempt so the body can be sent again after a re-login.
func (c *Client) UploadFile(ctx context.Context, path, fileName, mimeType string, open func() (io.ReadCloser, error)) (int, []byte, error) {
	return c.withAuth(ctx, func(token, orgID string) (int, []byte, error) {
		src, err := open()
		if err != nil {
			return 0, nil, err
		}
		pr, pw := io.Pipe()
		mw := multipart.NewWriter(pw)
		go func() {
			defer src.Close()
			h := textproto.MIMEHeader{}
			h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, fileName))
			h.Set("Content-Type", mimeType)
			part, err := mw.CreatePart(h)
			if err == nil {
				_, err = io.Copy(part, src)
			}
			if err == nil {
				err = mw.Close()
			}
			pw.CloseWithError(err)
		}()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, pr)
		if err != nil {
			pr.Close()
			return 0, nil, err
		}
		req.Header.Set("Content-Type", mw.FormDataContentType())
		return c.exec(c.upload, req, token, orgID)
	})
}

func (c *Client) send(ctx context.Context, method, path string, query url.Values, payload []byte, token, orgID string) (int, []byte, error) {
	target := c.baseURL + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var rdr io.Reader
	if payload != nil {
		rdr = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return c.exec(c.hc, req, token, orgID)
}

func (c *Client) exec(hc *http.Client, req *http.Request, token, orgID string) (int, []byte, error) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if orgID != "" {
		req.Header.Set("X-Organization-Id", orgID)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(data) > maxResponseBytes {
		data = append(data[:maxResponseBytes], []byte("\n…[truncated; narrow the query with filters or limit]")...)
	}
	return resp.StatusCode, data, nil
}
