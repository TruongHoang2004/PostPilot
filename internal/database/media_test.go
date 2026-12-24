package database_test

import (
	"slices"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestFindMediaAssets(t *testing.T) {
	onBothStores(t, func(t *testing.T, e *credEnv) {
		stranger, _ := e.workspace()
		add := func(name string) domain.MediaAsset {
			key := unique("uploads/" + name)
			a, err := e.store.CreateMediaAsset(e.ctx, &domain.MediaAsset{FileName: name, StorageKey: key, PublicURL: "https://cdn.example/" + key, MimeType: "video/mp4", FileSizeBytes: 7, DurationSeconds: 3})
			if err != nil {
				t.Fatal(err)
			}
			return *a
		}
		first, second, unasked := add("a b%20é.mp4"), add("B.mp4"), add("c.mp4")
		_ = unasked
		find := func(urls ...string) []domain.MediaAsset {
			found, err := e.store.FindMediaAssets(e.ctx, urls)
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		got := find(first.PublicURL, "https://cdn.example/unknown", second.PublicURL, first.PublicURL)
		if len(got) != 2 || !slices.ContainsFunc(got, func(a domain.MediaAsset) bool { return a.ID == first.ID }) || !slices.ContainsFunc(got, func(a domain.MediaAsset) bool { return a.ID == second.ID }) {
			t.Fatalf("found %+v", got)
		}
		one := find(first.PublicURL)
		if len(one) != 1 {
			t.Fatalf("found %+v", one)
		}
		read, err := e.store.GetMediaAsset(e.ctx, first.ID)
		if err != nil || one[0] != *read || one[0].StorageKey != first.StorageKey || one[0].MimeType != "video/mp4" || one[0].FileSizeBytes != 7 || one[0].DurationSeconds != 3 {
			t.Fatalf("found %+v, stored %+v, %v", one[0], read, err)
		}
		if got := find(); len(got) != 0 {
			t.Fatalf("no URL found %+v", got)
		}
		if got := find(first.PublicURL+"?x=1", first.PublicURL+"/", "HTTPS://CDN.EXAMPLE/"+first.StorageKey, ""); len(got) != 0 {
			t.Fatalf("another spelling found %+v", got)
		}
		if got, err := e.store.FindMediaAssets(stranger, []string{first.PublicURL}); err != nil || len(got) != 0 {
			t.Fatalf("another workspace found %+v, %v", got, err)
		}
		if _, err := e.store.FindMediaAssets(t.Context(), []string{first.PublicURL}); err == nil {
			t.Fatal("no workspace: no error")
		}
	})
}
