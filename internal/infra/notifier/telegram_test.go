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
	if err := n.Send(t.Context(), Message{Text: "❌ Đăng lỗi\n1484019104798726_122109062991578597 *x* `y`", ButtonText: "Mở bài", ButtonURL: "https://pp.example/?post=1"}); err != nil {
		t.Fatal(err)
	}
	if path != "/bot123:secret/sendMessage" || got["chat_id"] != "-100" {
		t.Fatalf("unexpected request path=%s body=%v", path, got)
	}
	if _, ok := got["parse_mode"]; ok {
		t.Fatal("messages must be plain text (no parse_mode)")
	}
	if text, _ := got["text"].(string); text != "❌ Đăng lỗi\n1484019104798726_122109062991578597 *x* `y`" {
		t.Fatalf("unexpected text %q", got["text"])
	}
	if markup, _ := json.Marshal(got["reply_markup"]); string(markup) != `{"inline_keyboard":[[{"text":"Mở bài","url":"https://pp.example/?post=1"}]]}` {
		t.Fatalf("unexpected button %s", markup)
	}
	got = nil
	if err := n.Send(t.Context(), Message{Text: "x", ButtonText: "Mở bài", ButtonURL: "http://localhost:3000/?post=1"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["reply_markup"]; ok {
		t.Fatal("Telegram refuses local button URLs, so the button must be left out")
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
	if err := n.Send(t.Context(), Message{Text: strings.Repeat("x", 5000)}); err == nil {
		t.Fatal("a rejected message must return an error")
	}
	if !strings.Contains(logs.String(), "chat not found") || strings.Contains(logs.String(), "secret") {
		t.Fatalf("log must carry the reason and never the token: %s", logs.String())
	}
	if NewTelegramNotifier("", "", slog.New(slog.DiscardHandler)).Send(t.Context(), Message{Text: "t"}) == nil {
		t.Fatal("an unconfigured notifier must report it is disabled")
	}
}
