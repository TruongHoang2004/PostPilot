package facebook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

type handlerRoundTripper struct {
	handler http.HandlerFunc
}

func (hrt handlerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	hrt.handler(rec, req)
	return rec.Result(), nil
}

func newMockClient(fn http.HandlerFunc) *Client {
	return NewClient("https://graph.facebook.com", "v20.0").WithHTTPClient(&http.Client{
		Transport: handlerRoundTripper{handler: fn},
	})
}

func TestPublishPhotoAlbumAndRateLimitParsing(t *testing.T) {
	var photoUploads int32

	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Page-Usage", `{"call_count":35,"total_cputime":12,"total_time":24}`)

		if strings.HasSuffix(r.URL.Path, "/123456/photos") {
			count := atomic.AddInt32(&photoUploads, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "photo_fbid_" + string(rune('0'+count)),
			})
			return
		}

		if strings.HasSuffix(r.URL.Path, "/123456/feed") {
			_ = r.ParseForm()
			attached := r.FormValue("attached_media")
			if !strings.Contains(attached, "photo_fbid_1") || !strings.Contains(attached, "photo_fbid_2") {
				t.Errorf("expected attached_media to contain uploaded photo IDs, got %s", attached)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "123456_999888777",
			})
			return
		}

		http.NotFound(w, r)
	})

	post := &domain.Post{
		MediaType: domain.MediaTypeAlbum,
		Content:   "Autumn 2026 Collection",
		MediaURLs: []string{
			"https://cdn.example.com/img1.jpg",
			"https://cdn.example.com/img2.jpg",
		},
	}

	outcome, err := client.PublishPost(context.Background(), "123456", "EAAB_test_token", post)
	if err != nil {
		t.Fatalf("unexpected publish error: %v", err)
	}

	if outcome.FBPostID != "123456_999888777" {
		t.Fatalf("expected FBPostID 123456_999888777, got %s", outcome.FBPostID)
	}
	if len(outcome.Steps) != 3 {
		t.Fatalf("expected 3 steps (2 photo uploads + 1 feed post), got %d", len(outcome.Steps))
	}
	if outcome.FinalRateLimit.CallCount != 35 {
		t.Fatalf("expected rate limit call_count=35, got %d", outcome.FinalRateLimit.CallCount)
	}
}

func TestPublishVideoChunked(t *testing.T) {
	var transferCount int32

	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data") {
			atomic.AddInt32(&transferCount, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"start_offset": "0",
				"end_offset":   "10",
			})
			return
		}

		_ = r.ParseForm()
		phase := r.FormValue("upload_phase")
		switch phase {
		case "start":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"upload_session_id": "sess_777",
				"video_id":          "vid_888",
			})
		case "finish":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"post_id": "123456_vid_888",
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	dummyVideo := []byte("0123456789ABCDEFGHIJ") // 20 bytes, chunkSize = 8 -> 3 chunks

	outcome, err := client.PublishVideoChunked(context.Background(), "123456", "EAAB_token", "Video test", dummyVideo, 8)
	if err != nil {
		t.Fatalf("unexpected chunked video error: %v", err)
	}

	if atomic.LoadInt32(&transferCount) != 3 {
		t.Fatalf("expected 3 chunk transfers, got %d", transferCount)
	}
	if outcome.FBPostID != "123456_vid_888" {
		t.Fatalf("expected FBPostID 123456_vid_888, got %s", outcome.FBPostID)
	}
}

func TestGraphAPIErrorClassification(t *testing.T) {
	tokenErr := &GraphAPIError{HTTPStatus: 400, Code: 190, ErrorSubcode: 463, Message: "Session has expired"}
	if !tokenErr.IsTokenInvalid() || tokenErr.IsRetryable() {
		t.Fatalf("code 190 must be classified as token invalid and non-retryable")
	}

	rateErr := &GraphAPIError{HTTPStatus: 400, Code: 32, Message: "Page request limit reached"}
	if !rateErr.IsRateLimited() || !rateErr.IsRetryable() {
		t.Fatalf("code 32 must be classified as rate-limited and retryable")
	}
}

func TestPublisherAdapter(t *testing.T) {
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/debug_token") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"app_id":     "123456",
					"is_valid":   true,
					"expires_at": 1799999999,
					"scopes":     []string{"pages_manage_posts"},
				},
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/feed") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "123456_fb_feed_999",
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	adapter := NewPublisherAdapter(client)
	if adapter.Platform() != domain.PlatformFacebook {
		t.Fatalf("expected platform FACEBOOK, got %s", adapter.Platform())
	}

	// Verify Token
	health, err := adapter.VerifyToken(context.Background(), "mock_access_token")
	if err != nil {
		t.Fatalf("unexpected verify token error: %v", err)
	}
	if !health.IsValid || health.ExpiresAt != 1799999999 {
		t.Fatalf("unexpected token health: %+v", health)
	}

	// Publish Post via Adapter
	res, err := adapter.Publish(context.Background(), domain.PublishRequest{
		Channel: domain.Channel{
			Platform:   domain.PlatformFacebook,
			ExternalID: "123456",
		},
		AccessToken: "mock_token",
		Post: &domain.Post{
			Content:   "Testing DDD PublisherAdapter",
			MediaType: domain.MediaTypeNone,
		},
	})
	if err != nil {
		t.Fatalf("unexpected publish error: %v", err)
	}
	if res.ExternalPostID != "123456_fb_feed_999" {
		t.Fatalf("expected external post ID 123456_fb_feed_999, got %s", res.ExternalPostID)
	}
}

func TestHostedReelUsesReturnedUploadURL(t *testing.T) {
	uploaded := false
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Host == "rupload.facebook.com" {
			if r.URL.Path != "/video-upload/v20.0/video-123" || r.Header.Get("file_url") != "https://cdn.example.com/reel.mp4" || r.Header.Get("Authorization") != "OAuth test-token" {
				t.Errorf("incorrect Reel upload request: %s", r.URL)
			}
			uploaded = true
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		_ = r.ParseForm()
		if r.FormValue("upload_phase") == "start" {
			_, _ = w.Write([]byte(`{"video_id":"video-123","upload_url":"https://rupload.facebook.com/video-upload/v20.0/video-123"}`))
			return
		}
		if !uploaded {
			t.Error("finish occurred before upload")
		}
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	out, err := client.PublishReelByURL(t.Context(), "page", "test-token", "caption", "https://cdn.example.com/reel.mp4")
	if err != nil || out == nil || out.FBPostID != "video-123" || !uploaded {
		t.Fatalf("Reel protocol failed: %v", err)
	}
}
func TestReelPostIDIsPrefixedWithThePageSoItCanBeCommentedOn(t *testing.T) {
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Host == "rupload.facebook.com" {
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		_ = r.ParseForm()
		if r.FormValue("upload_phase") == "start" {
			_, _ = w.Write([]byte(`{"video_id":"video-123","upload_url":"https://rupload.facebook.com/video-upload/v20.0/video-123"}`))
			return
		}
		// Real finish response: a bare post id, without the page prefix.
		_, _ = w.Write([]byte(`{"success":true,"message":"Video is Processing.","post_id":"122109062991578597"}`))
	})
	out, err := client.PublishReelByURL(t.Context(), "1484019104798726", "test-token", "caption", "https://cdn.example.com/reel.mp4")
	if err != nil || out.FBPostID != "1484019104798726_122109062991578597" {
		t.Fatalf("reel post id must be page-prefixed, got %q err=%v", out.FBPostID, err)
	}
	if got := pagePostID("page", "page_1"); got != "page_1" {
		t.Fatalf("an already prefixed id must stay unchanged, got %q", got)
	}
}

func TestReelRejectsUntrustedUploadHost(t *testing.T) {
	calls := 0
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = w.Write([]byte(`{"video_id":"123","upload_url":"https://attacker.example/upload"}`))
	})
	if _, err := client.PublishReelByURL(t.Context(), "page", "secret", "caption", "https://cdn.example.com/reel.mp4"); err == nil || calls != 1 {
		t.Fatal("must reject upload host without sending token")
	}
}

func TestPublishVideoSetsPreferredCoverAndToleratesCoverFailure(t *testing.T) {
	var thumbCalls int32
	var preferred, gotFile string
	graph := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/123456/videos"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "vid_1"})
		case strings.HasSuffix(r.URL.Path, "/vid_1/thumbnails"):
			atomic.AddInt32(&thumbCalls, 1)
			_ = r.ParseMultipartForm(1 << 20)
			preferred = r.FormValue("is_preferred")
			if f, _, err := r.FormFile("source"); err == nil {
				b := make([]byte, 16)
				n, _ := f.Read(b)
				gotFile = string(b[:n])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		default:
			http.NotFound(w, r)
		}
	})
	cover := func(status int, ctype string) *http.Client {
		return &http.Client{Transport: handlerRoundTripper{handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", ctype)
			w.WriteHeader(status)
			_, _ = w.Write([]byte("IMGBYTES"))
		}}}
	}
	post := &domain.Post{MediaType: domain.MediaTypeVideo, Content: "hi", MediaURLs: []string{"https://cdn.example.com/v.mp4", "https://cdn.example.com/cover.jpg"}}

	graph.WithAssetClient(cover(200, "image/jpeg"))
	outcome, err := graph.PublishPost(context.Background(), "123456", "tok", post)
	if err != nil || outcome.FBPostID != "vid_1" {
		t.Fatalf("publish: %v %+v", err, outcome)
	}
	if thumbCalls != 1 || preferred != "true" || gotFile != "IMGBYTES" {
		t.Fatalf("cover not uploaded as preferred thumbnail: calls=%d preferred=%q file=%q", thumbCalls, preferred, gotFile)
	}

	// A broken cover must not fail the publish (the video is already live; a retry would duplicate it).
	graph.WithAssetClient(cover(404, "text/html"))
	outcome, err = graph.PublishPost(context.Background(), "123456", "tok", post)
	last := outcome.Steps[len(outcome.Steps)-1]
	if err != nil || outcome.FBPostID != "vid_1" || last.Action != "SET_VIDEO_THUMBNAIL" || last.Error == nil {
		t.Fatalf("cover failure must be non-fatal and logged: err=%v step=%+v", err, last)
	}

	// No cover -> no thumbnail call.
	before := atomic.LoadInt32(&thumbCalls)
	post.MediaURLs = post.MediaURLs[:1]
	if _, err := graph.PublishPost(context.Background(), "123456", "tok", post); err != nil || atomic.LoadInt32(&thumbCalls) != before {
		t.Fatalf("thumbnail called without a cover: %v", err)
	}
}

func TestCoverFetchRejectsNonPublicHosts(t *testing.T) {
	c := NewClient("", "")
	for _, raw := range []string{"http://cdn.example.com/c.jpg", "https://127.0.0.1/c.jpg", "https://10.0.0.5/c.jpg", "https://169.254.169.254/latest"} {
		if _, _, err := c.fetchCover(context.Background(), raw); err == nil {
			t.Fatalf("fetched %s", raw)
		}
	}
}

func TestCommentOnLegacyBareReelIDFallsBackToThePagePrefixedID(t *testing.T) {
	var paths []string
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/122109062991578597/comments") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"(#12) singular statuses API is deprecated for versions v2.4 and higher","type":"OAuthException","code":12}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"comment-1"}`))
	})
	res, err := NewPublisherAdapter(client).Comment(t.Context(), domain.CommentRequest{
		Channel: domain.Channel{ExternalID: "1484019104798726"}, AccessToken: "t", ExternalObjectID: "122109062991578597", Message: "hi",
	})
	if err != nil || res.CommentID != "comment-1" || len(paths) != 2 || !strings.HasSuffix(paths[1], "/1484019104798726_122109062991578597/comments") {
		t.Fatalf("expected one fallback to the page-prefixed id, got paths=%v res=%+v err=%v", paths, res, err)
	}

	// Any other error is returned as is, without a second call.
	paths = nil
	client = newMockClient(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"message":"denied","type":"OAuthException","code":200}}`))
	})
	if _, err := NewPublisherAdapter(client).Comment(t.Context(), domain.CommentRequest{
		Channel: domain.Channel{ExternalID: "page"}, AccessToken: "t", ExternalObjectID: "123", Message: "hi",
	}); err == nil || len(paths) != 1 {
		t.Fatalf("a non-12 error must not trigger the fallback, paths=%v err=%v", paths, err)
	}
}
