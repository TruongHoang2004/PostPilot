package facebook

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestPostEngagementForVideosSkipsSharesAndBareReelIDsFallBackToThePagePrefix(t *testing.T) {
	var paths, fields []string
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		paths, fields = append(paths, r.URL.Path), append(fields, r.URL.Query().Get("fields"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v20.0/777": // bare reel id
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "(#12) singular statuses API is deprecated", "code": 12}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"reactions": map[string]any{"summary": map[string]any{"total_count": 9}},
				"comments":  map[string]any{"summary": map[string]any{"total_count": 4}},
				"shares":    map[string]any{"count": 3},
			})
		}
	})
	a := NewPublisherAdapter(client)
	page := domain.Channel{ExternalID: "555"}

	e, err := a.PostEngagement(context.Background(), domain.PostStatsRequest{Channel: page, AccessToken: "t", ExternalPostID: "888", MediaType: domain.MediaTypeVideo})
	if err != nil || e.Reactions != 9 || e.Comments != 4 || strings.Contains(fields[0], "shares") {
		t.Fatalf("video: %+v %v fields=%q", e, err, fields[0])
	}
	e, err = a.PostEngagement(context.Background(), domain.PostStatsRequest{Channel: page, AccessToken: "t", ExternalPostID: "777", MediaType: domain.MediaTypeReel})
	if err != nil || e.Shares != 3 || paths[len(paths)-1] != "/v20.0/555_777" {
		t.Fatalf("reel fallback: %+v %v paths=%q", e, err, paths)
	}
}

func TestPostEngagementReportsMissingOnlyForTheDoesNotExistAnswer(t *testing.T) {
	code, subcode := 100, 33
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "x", "code": code, "error_subcode": subcode}})
	})
	e, err := client.GetPostEngagement(context.Background(), "1_2", "t", true)
	if err != nil || !e.Missing {
		t.Fatalf("100/33 must read as missing: %+v %v", e, err)
	}
	code, subcode = 190, 0
	if _, err = client.GetPostEngagement(context.Background(), "1_2", "t", true); err == nil {
		t.Fatal("a token error must not read as a missing post")
	}
}

func TestPageSnapshotReadsFollowersAndFans(t *testing.T) {
	client := newMockClient(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v20.0/555" || r.URL.Query().Get("fields") != "followers_count,fan_count" {
			t.Errorf("unexpected call %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"followers_count": 1234, "fan_count": 1200, "id": "555"})
	})
	s, err := client.GetPageSnapshot(context.Background(), "555", "t")
	if err != nil || s.Followers != 1234 || s.Fans != 1200 {
		t.Fatalf("%+v %v", s, err)
	}
}
