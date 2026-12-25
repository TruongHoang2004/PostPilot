// Package youtubetest is a YouTube for tests: as strict as Google's documentation, and as unreliable as a test wants it.
package youtubetest

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
)

const (
	AccessToken  = "ya29.an-access-token" // accepted until Expire
	RefreshToken = "1//a-refresh-token"   // accepted until Disconnect
	Code         = "4/a-code"             // what the consent page would send back
	Channel      = "UC123"                // the token's channel until Move
)

// Server keeps upload sessions and videos the way YouTube does. The addresses of its sessions are secrets.
type Server struct {
	*httptest.Server
	closing chan struct{}
	asking  sync.Mutex // held while broken decides

	mu       sync.Mutex
	broken   func(call string, n int) *Fault
	sessions map[string]*session
	videos   []*Video
	calls    []string
	kinds    map[string]int
	taken    int    // transfers that have ended
	uploads  int    // that the quota still gives
	token    string // the access token that is accepted
	refresh  string // the refresh token that is accepted
	channel  string
	told     *string // the channel in the answer to an upload; nil: the one the video is on
	locked   string
	hidden   bool
}

type session struct {
	channel  string // of the token that has started it
	size     int
	received []byte
	metadata map[string]map[string]any
	video    string
}

// Video is one whose file has arrived completely.
type Video struct {
	ID       string
	Content  []byte
	Metadata map[string]map[string]any // "snippet" and "status" of the start
	Status   map[string]string         // uploadStatus, privacyStatus, failureReason, rejectionReason
}

// Fault is what goes wrong with a call. The zero Fault: the connection breaks before anything is done.
type Fault struct {
	Status  int // the answer, instead of anything else
	Body    string
	Header  map[string]string
	Keep    bool // of a file: the first CutAt bytes arrive before the connection breaks
	CutAt   int
	Mute    bool   // the call is carried out, and the connection breaks before the answer
	Hang    bool   // with Keep or Mute: the connection stays open, and the caller waits
	Unnamed bool   // the call is carried out, but about a finished video the answer says only that every byte has arrived
	Then    func() // called when that has been done, before the caller hears anything
}

// New starts a YouTube that knows one Google account with one channel.
func New(t testing.TB) *Server {
	y := &Server{closing: make(chan struct{}), sessions: map[string]*session{}, kinds: map[string]int{}, uploads: 100, token: AccessToken, refresh: RefreshToken, channel: Channel}
	y.Server = httptest.NewServer(http.HandlerFunc(y.serve))
	t.Cleanup(func() {
		close(y.closing)
		y.Close()
	})
	return y
}

// Break asks f before every call what goes wrong with it; nil: nothing. n counts the calls of the same kind from 1.
func (y *Server) Break(f func(call string, n int) *Fault) { y.change(func() { y.broken = f }) }

// Quota sets how many uploads can be started before the next midnight.
func (y *Server) Quota(uploads int) { y.change(func() { y.uploads = uploads }) }

// Expire ends the access token. The refresh token gets another one.
func (y *Server) Expire() { y.change(func() { y.token = "ya29.expired" }) }

// Disconnect withdraws the access of PostPilot.
func (y *Server) Disconnect() {
	y.change(func() { y.token, y.refresh = "ya29.withdrawn", "withdrawn" })
}

// Move lets the account act on another channel.
func (y *Server) Move(channel string) { y.change(func() { y.channel = channel }) }

// Tell sets the channel that the answers to uploads name, whatever is true; "": none.
func (y *Server) Tell(channel string) { y.change(func() { y.told = &channel }) }

// Lock gives all new videos this visibility, whatever their authors want.
func (y *Server) Lock(privacy string) { y.change(func() { y.locked = privacy }) }

// Hide lets YouTube list none of its videos.
func (y *Server) Hide(hidden bool) { y.change(func() { y.hidden = hidden }) }

// Process sets the state of all videos that YouTube has not finished yet.
func (y *Server) Process(upload, reason string) {
	y.change(func() {
		for _, v := range y.videos {
			if v.Status["uploadStatus"] == "uploaded" {
				v.Status["uploadStatus"] = upload
				switch upload {
				case "failed":
					v.Status["failureReason"] = reason
				case "rejected":
					v.Status["rejectionReason"] = reason
				}
			}
		}
	})
}

// Put adds a video that was not uploaded here.
func (y *Server) Put(v Video) { y.change(func() { y.videos = append(y.videos, &v) }) }

// Receive replaces what has arrived in a session, counted from 1.
func (y *Server) Receive(n int, data []byte) {
	y.change(func() { y.sessions[sessionID(n)].received = data })
}

// Received tells how much of a session, counted from 1, has arrived.
func (y *Server) Received(n int) (bytes int) {
	y.change(func() {
		if s := y.sessions[sessionID(n)]; s != nil {
			bytes = len(s.received)
		}
	})
	return bytes
}

func (y *Server) change(what func()) {
	y.mu.Lock()
	defer y.mu.Unlock()
	what()
}

// Calls returns what was asked for: START, SEND with the bytes of a later part, ASK, STATUS, CHANNEL, TOKEN, REVOKE.
func (y *Server) Calls() (calls []string) {
	y.change(func() { calls = slices.Clone(y.calls) })
	return calls
}

// Videos returns all videos whose files have arrived.
func (y *Server) Videos() (videos []Video) {
	y.change(func() {
		for _, v := range y.videos {
			shown := *v
			shown.Status = maps.Clone(v.Status)
			videos = append(videos, shown)
		}
	})
	return videos
}

// Live returns the videos that people can see or that can still become visible.
func (y *Server) Live() []Video {
	return slices.DeleteFunc(y.Videos(), func(v Video) bool {
		return slices.Contains([]string{"failed", "rejected", "deleted"}, v.Status["uploadStatus"])
	})
}

// Refusal is Google's answer with one of its reasons.
func Refusal(status int, reason string) *Fault {
	return &Fault{Status: status, Body: fmt.Sprintf(`{"error":{"code":%d,"message":"secret message of %s","errors":[{"message":"secret","domain":"youtube","reason":%q}]}}`, status, AccessToken, reason)}
}

func sessionID(n int) string { return fmt.Sprintf("upload-id-%030d", n) }

func kindOf(r *http.Request) string {
	switch r.Method + " " + r.URL.Path {
	case "POST /upload/youtube/v3/videos":
		return "START"
	case "PUT /upload/youtube/v3/videos":
		if strings.HasPrefix(r.Header.Get("Content-Range"), "bytes */") {
			return "ASK"
		}
		return "SEND"
	case "GET /youtube/v3/videos":
		return "STATUS"
	case "GET /youtube/v3/channels":
		return "CHANNEL"
	case "POST /token":
		return "TOKEN"
	case "POST /revoke":
		return "REVOKE"
	}
	return ""
}

func (y *Server) serve(w http.ResponseWriter, r *http.Request) {
	call := kindOf(r)
	if call == "" {
		http.NotFound(w, r)
		return
	}
	var broken func(string, int) *Fault
	var n int
	var allowed bool
	y.change(func() {
		y.kinds[call]++
		n, broken = y.kinds[call], y.broken
		allowed = call == "TOKEN" || call == "REVOKE" || r.Header.Get("Authorization") == "Bearer "+y.token
		record := call
		if call == "SEND" {
			record = strings.TrimSpace(call + " " + strings.TrimPrefix(r.Header.Get("Content-Range"), "bytes "))
		}
		y.calls = append(y.calls, record)
	})
	f := &Fault{Status: -1}
	if broken != nil {
		y.asking.Lock()
		if fault := broken(call, n); fault != nil {
			f = fault
		}
		y.asking.Unlock()
	}
	if !allowed {
		f = Refusal(http.StatusUnauthorized, "authError")
	}
	var reply *Fault // nil: the connection breaks
	switch {
	case f.Status > 0:
		reply = f
	case f.Status < 0 || f.Unnamed:
		reply = y.carryOut(call, r, f)
	case f.Mute || f.Keep:
		y.carryOut(call, r, f)
	}
	if call == "SEND" {
		y.change(func() { y.taken++ })
	}
	if f.Then != nil {
		f.Then()
	}
	if reply == nil {
		y.cut(w, r, f)
		return
	}
	answer(w, reply)
}

// Settle waits until n transfers have ended. A caller that breaks one off can ask before YouTube has noticed.
func (y *Server) Settle(n int) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		settled := false
		y.change(func() { settled = y.taken >= n })
		if settled {
			return
		}
	}
}

func answer(w http.ResponseWriter, f *Fault) {
	for name, value := range f.Header {
		w.Header().Set(name, value)
	}
	w.WriteHeader(f.Status)
	_, _ = io.WriteString(w, f.Body)
}

// cut breaks the connection, now or when the caller has gone.
func (y *Server) cut(w http.ResponseWriter, r *http.Request, f *Fault) {
	if f.Hang {
		select {
		case <-y.closing:
		case <-r.Context().Done():
		}
	}
	if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
		conn.Close()
	}
}

func (y *Server) carryOut(call string, r *http.Request, f *Fault) (reply *Fault) {
	bad := func(why string) *Fault { return &Fault{Status: http.StatusBadRequest, Body: why} }
	switch call {
	case "START":
		return y.start(r)
	case "SEND":
		return y.send(r, f)
	case "ASK":
		y.change(func() {
			s := y.sessions[r.URL.Query().Get("upload_id")]
			switch {
			case s == nil:
				reply = &Fault{Status: http.StatusNotFound}
			case r.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", s.size):
				reply = bad("bad question")
			default:
				reply = y.receipt(s, f)
			}
		})
	case "STATUS":
		y.change(func() {
			items := []any{}
			for _, v := range y.videos {
				if v.ID == r.URL.Query().Get("id") && r.URL.Query().Get("part") == "status" && !y.hidden {
					items = append(items, map[string]any{"id": v.ID, "status": v.Status})
				}
			}
			reply = asJSON(map[string]any{"items": items})
		})
	case "CHANNEL":
		y.change(func() {
			if r.URL.RawQuery != "part=snippet&mine=true" {
				reply = bad("bad question")
				return
			}
			reply = asJSON(map[string]any{"items": []any{map[string]any{"id": y.channel, "snippet": map[string]any{"title": "Kênh " + y.channel}}}})
		})
	case "TOKEN":
		form := func(name string) string { return r.PostFormValue(name) }
		y.change(func() {
			connects := form("grant_type") == "authorization_code" && form("code") == Code && form("code_verifier") != "" && form("redirect_uri") != ""
			renews := form("grant_type") == "refresh_token" && form("refresh_token") == y.refresh
			if !connects && !renews || form("client_id") == "" || form("client_secret") == "" {
				reply = &Fault{Status: http.StatusBadRequest, Body: `{"error":"invalid_grant","error_description":"secret"}`}
				return
			}
			y.token = fmt.Sprintf("ya29.an-access-token-%d", y.kinds[call])
			given := map[string]any{"access_token": y.token, "expires_in": 3599, "token_type": "Bearer"}
			if connects {
				y.refresh = RefreshToken
				given["refresh_token"] = y.refresh
				given["scope"] = "https://www.googleapis.com/auth/youtube.readonly https://www.googleapis.com/auth/youtube.upload"
			}
			reply = asJSON(given)
		})
	case "REVOKE":
		reply = &Fault{Status: http.StatusBadRequest, Body: `{"error":"invalid_token"}`}
		token := r.PostFormValue("token")
		y.change(func() {
			if token == y.refresh {
				y.token, y.refresh, reply = "ya29.revoked", "revoked", asJSON(struct{}{})
			}
		})
	}
	return reply
}

func asJSON(v any) *Fault {
	body, _ := json.Marshal(v)
	return &Fault{Status: http.StatusOK, Body: string(body), Header: map[string]string{"Content-Type": "application/json"}}
}

// videoType is the type YouTube wants for a file whose own type is not known; the others begin with video/.
const videoType = "application/octet-stream"

// start opens a session. A refused one uses up the quota as well.
func (y *Server) start(r *http.Request) (reply *Fault) {
	size, _ := strconv.Atoi(r.Header.Get("X-Upload-Content-Length"))
	s := &session{size: size}
	if json.NewDecoder(r.Body).Decode(&s.metadata) != nil || size <= 0 || r.URL.RawQuery != "uploadType=resumable&part=snippet,status" ||
		r.Header.Get("Content-Type") != "application/json; charset=UTF-8" || r.Header.Get("X-Upload-Content-Type") != videoType {
		return &Fault{Status: http.StatusBadRequest, Body: "bad start"}
	}
	title, description, privacy := fmt.Sprint(s.metadata["snippet"]["title"]), fmt.Sprint(s.metadata["snippet"]["description"]), fmt.Sprint(s.metadata["status"]["privacyStatus"])
	y.change(func() {
		y.uploads--
		switch {
		case y.uploads < 0:
			reply = Refusal(http.StatusForbidden, "quotaExceeded")
		case strings.TrimSpace(title) == "" || len(utf16.Encode([]rune(title))) > 100 || strings.ContainsAny(title, "<>"):
			reply = Refusal(http.StatusBadRequest, "invalidTitle")
		case len(description) > 5000 || strings.ContainsAny(description, "<>"):
			reply = Refusal(http.StatusBadRequest, "invalidDescription")
		case !slices.Contains([]string{"public", "unlisted", "private"}, privacy):
			reply = Refusal(http.StatusBadRequest, "invalidVideoMetadata")
		default:
			id := sessionID(len(y.sessions) + 1)
			s.channel, y.sessions[id] = y.channel, s
			reply = &Fault{Status: http.StatusOK, Header: map[string]string{"Location": y.URL + "/upload/youtube/v3/videos?uploadType=resumable&upload_id=" + id}}
		}
	})
	return reply
}

// send takes the rest of a file, from the byte at which it is.
func (y *Server) send(r *http.Request, f *Fault) (reply *Fault) {
	var s *session
	var from int
	span := r.Header.Get("Content-Range")
	y.change(func() {
		if s = y.sessions[r.URL.Query().Get("upload_id")]; s == nil {
			reply = &Fault{Status: http.StatusNotFound}
			return
		}
		if s.video != "" {
			reply = y.receipt(s, f)
			return
		}
		if span != "" {
			if _, err := fmt.Sscanf(span, "bytes %d-", &from); err != nil || span != fmt.Sprintf("bytes %d-%d/%d", from, s.size-1, s.size) {
				reply = &Fault{Status: http.StatusBadRequest, Body: "bad range " + span}
				return
			}
		}
		if from != len(s.received) || r.ContentLength != int64(s.size-from) || r.Header.Get("Content-Type") != videoType {
			reply = &Fault{Status: http.StatusBadRequest, Body: "bad offset"}
		}
	})
	if reply != nil {
		return reply
	}
	body := io.Reader(r.Body)
	if f.Keep {
		body = io.LimitReader(body, int64(f.CutAt))
	}
	data, _ := io.ReadAll(body)
	y.change(func() {
		if len(s.received) != from { // another process was faster
			reply = &Fault{Status: http.StatusServiceUnavailable}
			return
		}
		if s.received = append(s.received, data...); len(s.received) == s.size {
			s.video = fmt.Sprintf("video%06d", len(y.videos)+1)
			privacy := y.locked
			if privacy == "" {
				privacy = fmt.Sprint(s.metadata["status"]["privacyStatus"])
			}
			y.videos = append(y.videos, &Video{ID: s.video, Content: s.received, Metadata: s.metadata, Status: map[string]string{"uploadStatus": "uploaded", "privacyStatus": privacy}})
		}
		reply = y.receipt(s, f)
	})
	return reply
}

// receipt is the answer of a session: the video, or how much has arrived. The lock is held.
func (y *Server) receipt(s *session, f *Fault) *Fault {
	if s.video != "" && !f.Unnamed {
		channel := s.channel
		if y.told != nil {
			channel = *y.told
		}
		return &Fault{Status: http.StatusCreated, Body: fmt.Sprintf(`{"kind":"youtube#video","id":%q,"snippet":{"title":"secret","channelId":%q}}`, s.video, channel)}
	}
	part := &Fault{Status: http.StatusPermanentRedirect}
	if len(s.received) > 0 {
		part.Header = map[string]string{"Range": fmt.Sprintf("bytes=0-%d", len(s.received)-1)}
	}
	return part
}
