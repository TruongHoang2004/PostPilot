package facebook

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// stepTransport answers the connect calls until failAt, where the connection breaks.
type stepTransport struct {
	failAt string
}

func (s stepTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	step := "exchange"
	switch {
	case r.URL.Query().Get("grant_type") != "":
		step = "long"
	case strings.HasSuffix(r.URL.Path, "/me"):
		step = "me"
	case strings.HasSuffix(r.URL.Path, "/me/accounts"):
		step = "accounts"
	}
	if step == s.failAt {
		return nil, errors.New("connection reset")
	}
	body := map[string]string{
		"exchange": `{"access_token":"tok-short"}`, "long": `{"access_token":"tok-long"}`, "me": `{"id":"u1","name":"User"}`,
		"accounts": `{"data":[{"id":"p1","name":"Page","category":"Shop","access_token":"tok-page"}]}`,
	}[step]
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestConnectorErrorsCarryNoSecrets(t *testing.T) {
	app := domain.OAuthApp{ClientID: "app", ClientSecret: "s3cret-value", RedirectURI: "https://pp.example/cb"}
	for failAt, want := range map[string]string{
		"exchange": "Facebook token exchange failed; verify app configuration and reconnect",
		"long":     "Facebook token exchange failed; verify the app configuration and reconnect",
		"accounts": "cannot load Facebook Pages; reconnect and verify Page permissions",
	} {
		a := NewPublisherAdapter(NewClient("", "v20.0").WithHTTPClient(&http.Client{Transport: stepTransport{failAt}}))
		grant, err := a.Exchange(t.Context(), app, "the-code", "")
		if err == nil {
			_, err = a.ListAccounts(t.Context(), app, *grant)
		}
		var safe *domain.ConnectError
		if !errors.As(err, &safe) || err.Error() != want || errors.Unwrap(err) != nil {
			t.Errorf("%s: got %v", failAt, err)
		}
	}
}

func TestConnectorListsPagesWithoutKnowingTheAccount(t *testing.T) {
	a := NewPublisherAdapter(NewClient("", "v20.0").WithHTTPClient(&http.Client{Transport: stepTransport{"me"}}))
	listing, err := a.ListAccounts(t.Context(), domain.OAuthApp{}, domain.ConnectGrant{AccessToken: "tok"})
	if err != nil || listing.AccountID != "" || len(listing.Accounts) != 1 ||
		listing.Accounts[0] != (domain.ConnectableAccount{ExternalID: "p1", Name: "Page", Category: "Shop", AccessToken: "tok-page"}) {
		t.Fatalf("got %+v %v", listing, err)
	}
}
