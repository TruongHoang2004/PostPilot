package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func call(t *testing.T, s *Server, h http.Handler, role, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	authenticateTestRole(t, s, req, role, "")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOrgWideRoutesRejectMembers(t *testing.T) {
	s, h, _ := setupTestServer(t)
	for _, c := range [][3]string{
		{"GET", "/api/v1/audit-logs", ""},
		{"GET", "/api/v1/channel-groups/x/permissions", ""},
		{"POST", "/api/v1/media/presign", `{"file_name":"a.png"}`},
		{"POST", "/api/v1/ai/generate", `{"topic":"x"}`},
	} {
		if rec := call(t, s, h, "VIEWER", c[0], c[1], c[2]); rec.Code != http.StatusForbidden {
			t.Errorf("viewer %s %s = %d, want 403: %s", c[0], c[1], rec.Code, rec.Body.String())
		}
	}
}

func TestCanChangeMembership(t *testing.T) {
	const o, a, m = domain.OrgRoleOwner, domain.OrgRoleAdmin, domain.OrgRoleMember
	for _, c := range []struct {
		actor, current, next domain.OrgRole
		want                 bool
	}{
		{a, "", o, false}, {a, a, o, false}, {a, o, m, false}, {a, o, "", false},
		{a, "", a, true}, {a, m, "", true}, {m, "", m, false},
		{o, a, o, true}, {o, o, "", true},
	} {
		if got := domain.CanChangeMembership(c.actor, c.current, c.next); got != c.want {
			t.Errorf("CanChangeMembership(%q, %q, %q) = %v, want %v", c.actor, c.current, c.next, got, c.want)
		}
	}
}

func TestDraftLeavesAndReturnsToTheTray(t *testing.T) {
	s, h, store := setupTestServer(t)
	decode := func(rec *httptest.ResponseRecorder, want int, out any) {
		t.Helper()
		if rec.Code != want {
			t.Fatalf("status %d, want %d: %s", rec.Code, want, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	tray := func() []domain.LibraryItem {
		var out struct{ Items []domain.LibraryItem }
		decode(call(t, s, h, "OWNER", "GET", "/api/v1/library?unscheduled=true", ""), 200, &out)
		return out.Items
	}
	channel, err := store.UpsertChannel(domain.WithTenantContext(t.Context(), domain.DefaultTenantContext()),
		&domain.Channel{Platform: domain.PlatformFacebook, ExternalID: "page-1", Name: "Page", IsActive: true, TokenStatus: domain.TokenStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	var item domain.LibraryItem
	decode(call(t, s, h, "OWNER", "POST", "/api/v1/library", `{"content":"draft card"}`), 201, &item)

	var scheduled struct{ Posts []domain.Post }
	body := `{"channel_id":"` + channel.ID + `","scheduled_at":"2099-01-01T09:00:00Z","delete_after_publish":true}`
	decode(call(t, s, h, "OWNER", "POST", "/api/v1/library/"+item.ID+"/schedule", body), 201, &scheduled)
	if got := tray(); len(got) != 0 {
		t.Fatalf("scheduled draft is still in the tray: %+v", got)
	}

	var back domain.LibraryItem
	path := "/api/v1/posts/" + scheduled.Posts[0].ID + "/unschedule"
	decode(call(t, s, h, "OWNER", "POST", path, ""), 200, &back)
	if got := tray(); back.ID != item.ID || len(got) != 1 {
		t.Fatalf("want the same draft back, got %s, tray %+v", back.ID, got)
	}
	if rec := call(t, s, h, "OWNER", "POST", path, ""); rec.Code != http.StatusConflict {
		t.Fatalf("second unschedule = %d, want 409", rec.Code)
	}
}
