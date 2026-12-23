package crypto

import "testing"

func TestOAuthStateCarriesTheFlow(t *testing.T) {
	flow := OAuthFlow{Purpose: OAuthConnect, Platform: "FACEBOOK", OrgID: "o", UserID: "u"}
	state := SignOAuthState(flow, "secret")
	if got, err := VerifyOAuthState(state, "secret"); err != nil || got != flow {
		t.Fatalf("got %+v %v", got, err)
	}
	if SignOAuthState(flow, "secret") == state {
		t.Fatal("two states of the same flow must differ")
	}
}

func TestPKCE(t *testing.T) {
	// RFC 7636, appendix B.
	if got := PKCEChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatalf("challenge %s", got)
	}
	v := PKCEVerifier("state-a", "secret")
	if len(v) != 43 || v != PKCEVerifier("state-a", "secret") {
		t.Fatalf("a verifier must be stable and 43 characters, got %q", v)
	}
	if v == PKCEVerifier("state-b", "secret") || v == PKCEVerifier("state-a", "other") {
		t.Fatal("a verifier must depend on the state and the secret")
	}
}
