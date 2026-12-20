package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// pngHeader is enough for http.DetectContentType to report image/png.
var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00")

type uploadAPI struct {
	srv        *httptest.Server
	logins     atomic.Int32
	uploads    atomic.Int32
	rejectOnce atomic.Bool
	lastName   atomic.Value // string
	lastMIME   atomic.Value // string
	lastBody   atomic.Value // []byte
}

func newUploadAPI(t *testing.T) *uploadAPI {
	t.Helper()
	u := &uploadAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		u.logins.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok", "organizations": []map[string]any{{"id": "org-1"}}})
	})
	mux.HandleFunc("POST /api/v1/media/upload", func(w http.ResponseWriter, r *http.Request) {
		if u.rejectOnce.CompareAndSwap(true, false) {
			http.Error(w, `{"error":"expired"}`, http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-Organization-Id") != "org-1" {
			http.Error(w, `{"error":"no auth"}`, http.StatusUnauthorized)
			return
		}
		mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "multipart/form-data" {
			http.Error(w, `{"error":"not multipart"}`, http.StatusBadRequest)
			return
		}
		part, err := multipart.NewReader(r.Body, params["boundary"]).NextPart()
		if err != nil || part.FormName() != "file" {
			http.Error(w, `{"error":"file is required"}`, http.StatusBadRequest)
			return
		}
		data, _ := io.ReadAll(part)
		u.uploads.Add(1)
		u.lastName.Store(part.FileName())
		u.lastMIME.Store(part.Header.Get("Content-Type"))
		u.lastBody.Store(data)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"public_url": "https://cdn.example.com/" + part.FileName(), "file_name": part.FileName(),
			"file_size": len(data), "mime_type": part.Header.Get("Content-Type"),
			"media_asset": map[string]any{"id": "asset-1"},
		})
	})
	u.srv = httptest.NewServer(mux)
	t.Cleanup(u.srv.Close)
	return u
}

func runUpload(t *testing.T, u *uploadAPI, opts Options, lines ...string) []map[string]any {
	t.Helper()
	srv := NewServerWithOptions(NewClient(u.srv.URL, "a@b.c", "pw", ""), opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	var res []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("stdout line is not JSON (%q): %v", l, err)
		}
		res = append(res, m)
	}
	return res
}

func mediaDir(t *testing.T) (string, MediaRoots) {
	t.Helper()
	dir := t.TempDir()
	roots, err := NewMediaRoots([]string{dir})
	if err != nil {
		t.Fatal(err)
	}
	return roots[0], roots
}

func toolNames(m map[string]any) map[string]bool {
	names := map[string]bool{}
	for _, x := range m["result"].(map[string]any)["tools"].([]any) {
		names[x.(map[string]any)["name"].(string)] = true
	}
	return names
}

func TestUploadMediaOnlyRegisteredWhenEnabled(t *testing.T) {
	u := newUploadAPI(t)
	_, roots := mediaDir(t)
	list := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`

	if toolNames(runUpload(t, u, Options{}, list)[0])["upload_media"] {
		t.Error("upload_media must not be registered without media dirs")
	}
	if toolNames(runUpload(t, u, Options{ReadOnly: true, MediaRoots: roots}, list)[0])["upload_media"] {
		t.Error("upload_media must not be registered in read-only mode")
	}
	if !toolNames(runUpload(t, u, Options{MediaRoots: roots}, list)[0])["upload_media"] {
		t.Error("upload_media should be registered when media dirs are set")
	}
}

func TestUploadMediaSendsFileAndReturnsPublicURL(t *testing.T) {
	u := newUploadAPI(t)
	dir, roots := mediaDir(t)
	content := append(append([]byte{}, pngHeader...), bytes.Repeat([]byte{7}, 2048)...)
	if err := os.WriteFile(filepath.Join(dir, "banner.png"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	u.rejectOnce.Store(true) // the body must be sent again after re-login

	res := runUpload(t, u, Options{MediaRoots: roots}, call(1, "upload_media", `{"file_path":"banner.png","file_name":"../../promo.png"}`))
	text, isErr := resultText(t, res[0])
	if isErr {
		t.Fatalf("upload failed: %s", text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result is not JSON: %s", text)
	}
	if out["public_url"] != "https://cdn.example.com/promo.png" || out["media_asset_id"] != "asset-1" {
		t.Errorf("unexpected result: %v", out)
	}
	if !strings.Contains(out["next"].(string), "IMAGE") {
		t.Errorf("hint should point to IMAGE: %v", out["next"])
	}
	if n := u.logins.Load(); n != 2 {
		t.Errorf("logins = %d, want 2 (re-login after 401)", n)
	}
	if name, _ := u.lastName.Load().(string); name != "promo.png" {
		t.Errorf("file name sent = %q, directory parts must be dropped", name)
	}
	if mt, _ := u.lastMIME.Load().(string); mt != "image/png" {
		t.Errorf("mime sent = %q", mt)
	}
	if body, _ := u.lastBody.Load().([]byte); !bytes.Equal(body, content) {
		t.Errorf("uploaded %d bytes, want the exact file (%d bytes)", len(body), len(content))
	}
}

func TestUploadMediaRefusesUnsafeFiles(t *testing.T) {
	u := newUploadAPI(t)
	dir, roots := mediaDir(t)
	outside := t.TempDir()
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(outside, "secret.png"), pngHeader)
	write(filepath.Join(dir, "notes.txt"), []byte("hello"))
	write(filepath.Join(dir, "id_rsa.png"), []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n"))
	write(filepath.Join(dir, "fake.mp4"), []byte("just some text pretending to be a video"))
	write(filepath.Join(dir, "empty.jpg"), nil)
	if err := os.Symlink(filepath.Join(outside, "secret.png"), filepath.Join(dir, "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub.png"), 0o700); err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"outside root (absolute)": filepath.Join(outside, "secret.png"),
		"outside root (dotdot)":   "../" + filepath.Base(outside) + "/secret.png",
		"symlink out of root":     "link.png",
		"unsupported extension":   "notes.txt",
		"renamed key file":        "id_rsa.png",
		"text as video":           "fake.mp4",
		"empty file":              "empty.jpg",
		"directory":               "sub.png",
		"missing":                 "nope.png",
	}
	var lines []string
	var names []string
	i := 1
	for name, p := range cases {
		b, _ := json.Marshal(map[string]string{"file_path": p})
		lines = append(lines, call(i, "upload_media", string(b)))
		names = append(names, name)
		i++
	}
	res := runUpload(t, u, Options{MediaRoots: roots}, lines...)
	for idx, m := range res {
		if text, isErr := resultText(t, m); !isErr {
			t.Errorf("%s: expected refusal, got %s", names[idx], text)
		}
	}
	if n := u.uploads.Load(); n != 0 {
		t.Errorf("%d refused files reached the API", n)
	}
}

func TestNewMediaRootsRejectsBadDirs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{file, filepath.Join(t.TempDir(), "missing")} {
		if _, err := NewMediaRoots([]string{d}); err == nil {
			t.Errorf("NewMediaRoots(%q) should fail", d)
		}
	}
}
