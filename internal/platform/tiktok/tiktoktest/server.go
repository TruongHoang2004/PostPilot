// Package tiktoktest is a TikTok for tests: as strict as TikTok's documentation, and as unreliable as a test wants it.
package tiktoktest

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	AccessToken  = "act.an-access-token"  // accepted until Expire
	RefreshToken = "rft.a-refresh-token"  // accepted until it is used once, or until Disconnect
	Code         = "a-code"               // what the consent page would send back
	Account      = "-000an-open-id"       // the token's account
	VerifiedSite = "https://now.example/" // TikTok fetches files from there only
)

// What the owner of the account can see of a video, and what the status call says about it.
const (
	Downloading = "PROCESSING_DOWNLOAD"
	InInbox     = "SEND_TO_USER_INBOX"
	Posted      = "PUBLISH_COMPLETE"
	Failed      = "FAILED"
)

const (
	startsPerMinute = 6
	openPerDay      = 5
	firstPostID     = 7_400_000_000_000_000_001 // needs more than 53 bits
)

// Server keeps videos the way TikTok does. Its names for them are secrets.
type Server struct {
	*httptest.Server
	closing chan struct{}
	asking  sync.Mutex // held while broken decides

	mu       sync.Mutex
	broken   func(call string, n int) *Fault
	fetch    func(path string) ([]byte, bool)
	videos   []*Video
	starts   []time.Time
	calls    []string
	kinds    map[string]int
	scopes   []string
	token    string // the access token that is accepted
	refresh  string // the refresh token that is accepted
	passed   time.Duration
	quiet    bool // refusals come with HTTP 200
	moderate bool // public ids appear with Moderate only
}

// Video is one that TikTok was asked to fetch.
type Video struct {
	ID         string // TikTok's name for the publication
	URL        string
	Content    []byte
	State      string
	FailReason string
	PostID     int64 // 0: private, or not moderated yet
	started    time.Time
	forgotten  bool
}

// Open reports whether people can see the video, or the owner of the account can still post it.
func (v Video) Open() bool { return v.State != Failed }

// Fault is what goes wrong with a call. The zero Fault: the connection breaks before anything is done.
type Fault struct {
	Status int // the answer, instead of anything else
	Body   string
	Done   bool // the call is carried out all the same
	Hang   bool // the connection stays open, and the caller waits
}

// New starts a TikTok that knows one account.
func New(t testing.TB) *Server {
	s := &Server{closing: make(chan struct{}), kinds: map[string]int{}, scopes: []string{"user.info.basic", "video.upload"}, token: AccessToken, refresh: RefreshToken,
		fetch: func(string) ([]byte, bool) { return []byte("a video"), true }}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() {
		close(s.closing)
		s.Close()
	})
	return s
}

func (s *Server) change(what func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	what()
}

// Break asks f before every call what goes wrong with it; nil: nothing. n counts the calls of the same kind from 1.
func (s *Server) Break(f func(call string, n int) *Fault) { s.change(func() { s.broken = f }) }

// Site sets what TikTok finds on the verified site. path has its query with it. false: there is no such file.
func (s *Server) Site(fetch func(path string) ([]byte, bool)) { s.change(func() { s.fetch = fetch }) }

// Quiet lets refusals come with HTTP 200, as TikTok sometimes does.
func (s *Server) Quiet() { s.change(func() { s.quiet = true }) }

// Grant sets what the owner of the account allows.
func (s *Server) Grant(scopes ...string) { s.change(func() { s.scopes = scopes }) }

// Expire ends the access token. The refresh token gets another one.
func (s *Server) Expire() { s.change(func() { s.token = "act.expired" }) }

// Disconnect withdraws the access of PostPilot.
func (s *Server) Disconnect() {
	s.change(func() { s.token, s.refresh = "act.withdrawn", "withdrawn" })
}

// Pass lets time go by at TikTok.
func (s *Server) Pass(d time.Duration) { s.change(func() { s.passed += d }) }

func (s *Server) now() time.Time { return time.Now().Add(s.passed) }

// Work lets TikTok fetch all videos it was asked for. They are in the inbox afterwards, or have failed.
func (s *Server) Work() {
	s.change(func() {
		for _, v := range s.videos {
			if v.State != Downloading {
				continue
			}
			content, ok := s.fetch(strings.TrimPrefix(v.URL, VerifiedSite))
			if !ok {
				v.State, v.FailReason = Failed, "video_pull_failed"
				continue
			}
			v.Content, v.State = content, InInbox
		}
	})
}

// Fail lets TikTok give up all videos it has not put into the inbox yet.
func (s *Server) Fail(reason string) { s.fail(Downloading, reason) }

// Discard is the owner of the account who throws the videos in the inbox away.
func (s *Server) Discard() { s.fail(InInbox, "publish_cancelled") }

func (s *Server) fail(state, reason string) {
	s.change(func() {
		for _, v := range s.videos {
			if v.State == state {
				v.State, v.FailReason = Failed, reason
			}
		}
	})
}

// PostAll is the owner of the account who posts all videos in the inbox. Private ones never get a public id.
func (s *Server) PostAll(private bool) {
	s.change(func() {
		for i, v := range s.videos {
			if v.State != InInbox {
				continue
			}
			if v.State = Posted; !private {
				v.PostID = firstPostID + int64(i)
			}
		}
	})
}

// Moderating holds the public ids back until it is called with false.
func (s *Server) Moderating(on bool) { s.change(func() { s.moderate = on }) }

// Forget lets TikTok know nothing about its videos any more.
func (s *Server) Forget() {
	s.change(func() {
		for _, v := range s.videos {
			v.forgotten = true
		}
	})
}

// Calls returns what was asked for: INIT, STATUS, ACCOUNT, TOKEN, REVOKE.
func (s *Server) Calls() (calls []string) {
	s.change(func() { calls = slices.Clone(s.calls) })
	return calls
}

// Videos returns all videos TikTok was asked to fetch.
func (s *Server) Videos() (videos []Video) {
	s.change(func() {
		for _, v := range s.videos {
			videos = append(videos, *v)
		}
	})
	return videos
}

// Live returns the videos that people can see, or that can still be posted.
func (s *Server) Live() []Video {
	return slices.DeleteFunc(s.Videos(), func(v Video) bool { return !v.Open() })
}

// Refusal is TikTok's answer with one of its words.
func Refusal(status int, word string) *Fault {
	return &Fault{Status: status, Body: fmt.Sprintf(`{"data":{},"error":{"code":%q,"message":"secret message of %s","log_id":"20261225LOG"}}`, word, AccessToken)}
}

var words = map[string]int{"invalid_param": 400, "invalid_publish_id": 400, "access_token_invalid": 401, "scope_not_authorized": 401,
	"spam_risk_too_many_pending_share": 403, "url_ownership_unverified": 403, "rate_limit_exceeded": 429}

func (s *Server) refuse(word string) *Fault {
	status := words[word]
	if status == 0 {
		panic("tiktoktest: unknown word " + word)
	}
	if s.quiet {
		status = http.StatusOK
	}
	return Refusal(status, word)
}

func (s *Server) refuseToken(word string) *Fault {
	status := http.StatusBadRequest
	if s.quiet {
		status = http.StatusOK
	}
	return &Fault{Status: status, Body: fmt.Sprintf(`{"error":%q,"error_description":"secret %s","log_id":"20261225LOG"}`, word, RefreshToken)}
}

func answered(data any) *Fault {
	body, _ := json.Marshal(map[string]any{"data": data, "error": map[string]string{"code": "ok", "message": "", "log_id": "20261225LOG"}})
	return &Fault{Status: http.StatusOK, Body: string(body)}
}

func kindOf(r *http.Request) string {
	switch r.Method + " " + r.URL.Path {
	case "POST /v2/post/publish/inbox/video/init/":
		return "INIT"
	case "POST /v2/post/publish/status/fetch/":
		return "STATUS"
	case "GET /v2/user/info/":
		return "ACCOUNT"
	case "POST /v2/oauth/token/":
		return "TOKEN"
	case "POST /v2/oauth/revoke/":
		return "REVOKE"
	}
	return ""
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	call := kindOf(r)
	if call == "" {
		http.NotFound(w, r)
		return
	}
	body, _ := io.ReadAll(r.Body) // to its end, so that the server notices when the caller goes away
	var broken func(string, int) *Fault
	var n int
	s.change(func() {
		s.kinds[call]++
		n, broken = s.kinds[call], s.broken
		s.calls = append(s.calls, call)
	})
	var f *Fault
	if broken != nil {
		s.asking.Lock()
		f = broken(call, n)
		s.asking.Unlock()
	}
	var reply *Fault
	if f == nil || f.Done {
		s.change(func() { reply = s.carryOut(call, r, body) })
	}
	if f != nil {
		reply = f
	}
	if reply.Status == 0 {
		s.cut(w, r, f)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(reply.Status)
	_, _ = io.WriteString(w, reply.Body)
}

// cut breaks the connection, now or when the caller has gone.
func (s *Server) cut(w http.ResponseWriter, r *http.Request, f *Fault) {
	if f.Hang {
		select {
		case <-s.closing:
		case <-r.Context().Done():
		}
	}
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

// carryOut answers as TikTok would. s.mu is held.
func (s *Server) carryOut(call string, r *http.Request, body []byte) *Fault {
	if call == "TOKEN" || call == "REVOKE" {
		form, err := url.ParseQuery(string(body))
		if err != nil || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" || form.Get("client_key") == "" || form.Get("client_secret") == "" {
			return s.refuseToken("invalid_client")
		}
		if call == "REVOKE" {
			return s.revoke(form)
		}
		return s.give(form)
	}
	if r.Header.Get("Authorization") != "Bearer "+s.token {
		return s.refuse("access_token_invalid")
	}
	needs := "video.upload"
	if call == "ACCOUNT" {
		needs = "user.info.basic"
	}
	if !slices.Contains(s.scopes, needs) {
		return s.refuse("scope_not_authorized")
	}
	if call == "ACCOUNT" {
		if r.URL.RawQuery != "fields=open_id,display_name" {
			return s.refuse("invalid_param")
		}
		return answered(map[string]any{"user": map[string]string{"open_id": Account, "display_name": "Bếp Nhà"}})
	}
	var asked struct {
		Source  map[string]string `json:"source_info"`
		Publish string            `json:"publish_id"`
	}
	if json.Unmarshal(body, &asked) != nil || r.Header.Get("Content-Type") != "application/json; charset=UTF-8" {
		return s.refuse("invalid_param")
	}
	if call == "INIT" {
		return s.start(asked.Source)
	}
	return s.tell(asked.Publish)
}

// start takes a video on. TikTok fetches it later.
func (s *Server) start(source map[string]string) *Fault {
	now := s.now()
	s.starts = append(slices.DeleteFunc(s.starts, func(at time.Time) bool { return now.Sub(at) >= time.Minute }), now)
	open := 0
	for _, v := range s.videos {
		if (v.State == Downloading || v.State == InInbox) && now.Sub(v.started) < 24*time.Hour {
			open++
		}
	}
	switch {
	case len(s.starts) > startsPerMinute:
		return s.refuse("rate_limit_exceeded")
	case !maps.Equal(source, map[string]string{"source": "PULL_FROM_URL", "video_url": source["video_url"]}):
		return s.refuse("invalid_param")
	case !strings.HasPrefix(source["video_url"], VerifiedSite):
		return s.refuse("url_ownership_unverified")
	case open >= openPerDay:
		return s.refuse("spam_risk_too_many_pending_share")
	}
	v := &Video{ID: fmt.Sprintf("v_inbox_url~v2.%019d", 7_300_000_000_000_000_000+len(s.videos)), URL: source["video_url"], State: Downloading, started: now}
	s.videos = append(s.videos, v)
	return answered(map[string]string{"publish_id": v.ID})
}

// tell says what became of a video.
func (s *Server) tell(id string) *Fault {
	for _, v := range s.videos {
		if v.ID != id || v.forgotten {
			continue
		}
		data := map[string]any{"status": v.State, "fail_reason": v.FailReason, "publicaly_available_post_id": []int64{}, "downloaded_bytes": len(v.Content)}
		if v.PostID != 0 && !s.moderate {
			data["publicaly_available_post_id"] = []int64{v.PostID}
		}
		return answered(data)
	}
	return s.refuse("invalid_publish_id")
}

// give hands out tokens. A refresh token works once.
func (s *Server) give(form url.Values) *Fault {
	connects := form.Get("grant_type") == "authorization_code" && form.Get("code") == Code && form.Get("redirect_uri") != ""
	renews := form.Get("grant_type") == "refresh_token" && form.Get("refresh_token") == s.refresh
	if !connects && !renews {
		return s.refuseToken("invalid_grant")
	}
	n := s.kinds["TOKEN"]
	s.token, s.refresh = fmt.Sprintf("%s-%d", AccessToken, n), fmt.Sprintf("%s-%d", RefreshToken, n)
	body, _ := json.Marshal(map[string]any{"access_token": s.token, "expires_in": 7200, "refresh_token": s.refresh, "refresh_expires_in": 15_552_000,
		"open_id": Account, "scope": strings.Join(s.scopes, ","), "token_type": "Bearer"})
	return &Fault{Status: http.StatusOK, Body: string(body)}
}

func (s *Server) revoke(form url.Values) *Fault {
	if form.Get("token") != s.token {
		return s.refuseToken("invalid_request")
	}
	s.token, s.refresh = "act.revoked", "revoked"
	return &Fault{Status: http.StatusOK, Body: "{}"}
}
