package notifier

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTelegramSendsPlainTextSoIDsWithUnderscoresDoNotBreakTheMessage(t *testing.T) {
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	n := NewTelegramNotifier("123:secret", "-100", slog.New(slog.DiscardHandler)).WithAPIBase(srv.URL)
	if err := n.SendAlert(t.Context(), "Đăng bài thất bại", "Bài: 1484019104798726_122109062991578597 *x* `y`"); err != nil {
		t.Fatal(err)
	}
	if path != "/bot123:secret/sendMessage" || got["chat_id"] != "-100" {
		t.Fatalf("unexpected request path=%s body=%v", path, got)
	}
	if _, ok := got["parse_mode"]; ok {
		t.Fatal("messages must be plain text (no parse_mode)")
	}
	if text, _ := got["text"].(string); !strings.HasPrefix(text, "🚨 [PostPilot] Đăng bài thất bại") || !strings.Contains(text, "1484019104798726_122109062991578597 *x* `y`") {
		t.Fatalf("unexpected text %q", got["text"])
	}
}

func TestTelegramLogsRejectionWithoutTheBotToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"ok":false,"description":"Bad Request: chat not found"}`))
	}))
	defer srv.Close()
	var logs bytes.Buffer
	n := NewTelegramNotifier("123:secret", "-100", slog.New(slog.NewTextHandler(&logs, nil))).WithAPIBase(srv.URL)
	if err := n.SendNotice(t.Context(), "Đã đăng bài", strings.Repeat("x", 5000)); err == nil {
		t.Fatal("a rejected message must return an error")
	}
	if !strings.Contains(logs.String(), "chat not found") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("log must carry the reason and never the token: %s", logs.String())
	}
	if NewTelegramNotifier("", "", slog.New(slog.DiscardHandler)).SendAlert(t.Context(), "t", "d") == nil {
		t.Fatal("an unconfigured notifier must report it is disabled")
	}
}
