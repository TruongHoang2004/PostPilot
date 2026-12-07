package database

import (
	"context"
	"errors"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

func TestLastOwnerCannotBeRemovedOrDemoted(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryStore()
	add := func(user string, role domain.OrgRole) error {
		_, err := store.AddOrganizationMember(ctx, &domain.OrganizationMember{OrganizationID: "org-guard", UserID: user, OrgRole: role})
		return err
	}
	if err := add("first", domain.OrgRoleOwner); err != nil {
		t.Fatal(err)
	}
	if err := add("first", domain.OrgRoleAdmin); !errors.Is(err, domain.ErrLastOwner) {
		t.Fatalf("demote = %v, want ErrLastOwner", err)
	}
	if err := store.RemoveOrganizationMember(ctx, "org-guard", "first"); !errors.Is(err, domain.ErrLastOwner) {
		t.Fatalf("remove = %v, want ErrLastOwner", err)
	}
	if err := add("second", domain.OrgRoleOwner); err != nil {
		t.Fatal(err)
	}
	if err := store.RemoveOrganizationMember(ctx, "org-guard", "first"); err != nil {
		t.Fatalf("remove with another owner left: %v", err)
	}
}
