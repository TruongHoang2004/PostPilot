package domain

import (
	"reflect"
	"testing"
)

// verify-token shows TokenInfo to workspace members. A new field is a decision about what may be shown.
func TestTokenInfoFields(t *testing.T) {
	typ := reflect.TypeFor[TokenInfo]()
	got := make([]string, 0, typ.NumField())
	for i := range typ.NumField() {
		got = append(got, typ.Field(i).Tag.Get("json"))
	}
	if want := []string{"is_valid", "app_id", "type", "expires_at", "scopes"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TokenInfo shows %q, want %q", got, want)
	}
}
