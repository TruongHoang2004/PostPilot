package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

// telegramMaxText is Telegram's limit for one message text (in characters).
const telegramMaxText = 4096

// TelegramNotifier sends operator notifications to one Telegram chat (TELEGRAM_BOT_TOKEN/TELEGRAM_CHAT_ID):
// publish failures, comment failures, expired Page tokens and successful publishes.
// Messages are plain text: post content, ids ("{page}_{post}") and Meta errors contain characters that
// Markdown would parse, and Telegram rejects the whole message on a parse error.
type TelegramNotifier struct {
	botToken   string
	chatID     string
	apiBase    string
	httpClient *http.Client
	logger     *slog.Logger
}

// NewTelegramNotifier initializes a new Telegram notification service.
func NewTelegramNotifier(botToken, chatID string, logger *slog.Logger) *TelegramNotifier {
	return &TelegramNotifier{
		botToken:   botToken,
		chatID:     chatID,
		apiBase:    "https://api.telegram.org",
		httpClient: &http.Client{Timeout: 10 * time.Second},
		logger:     logger,
	}
}

// WithAPIBase points the notifier at another Bot API base URL (tests).
func (t *TelegramNotifier) WithAPIBase(base string) *TelegramNotifier {
	t.apiBase = strings.TrimRight(base, "/")
	return t
}

// Enabled checks whether the Telegram notifier is configured.
func (t *TelegramNotifier) Enabled() bool {
	return t != nil && t.botToken != "" && t.chatID != ""
}

// Message is one notification: a short text and an optional button that opens a page.
type Message struct {
	Text       string
	ButtonText string
	ButtonURL  string
}

// Send delivers one message to the configured chat.
func (t *TelegramNotifier) Send(ctx context.Context, m Message) error {
	if !t.Enabled() {
		return errors.New("telegram notifications disabled: configure bot token and chat ID")
	}
	text := m.Text
	title, _, _ := strings.Cut(text, "\n")
	if utf8.RuneCountInString(text) > telegramMaxText {
		text = string([]rune(text)[:telegramMaxText-1]) + "…"
	}
	payload := map[string]any{
		"chat_id":              t.chatID,
		"text":                 text,
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	// Telegram rejects the whole message when a button URL is not public (localhost in development).
	if strings.HasPrefix(m.ButtonURL, "https://") {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]map[string]string{{{"text": m.ButtonText, "url": m.ButtonURL}}}}
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.apiBase+"/bot"+t.botToken+"/sendMessage", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.httpClient.Do(req)
	if err != nil {
		// The URL embeds the bot token: log only the error kind, never the request URL.
		var urlErr interface{ Unwrap() error }
		if errors.As(err, &urlErr) && urlErr.Unwrap() != nil {
			err = urlErr.Unwrap()
		}
		t.logger.Warn("telegram notification not sent", "title", title, "error", err)
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		t.logger.Warn("telegram notification rejected", "title", title, "status", resp.StatusCode, "response", string(body))
		return fmt.Errorf("telegram api returned status %d", resp.StatusCode)
	}
	return nil
}
