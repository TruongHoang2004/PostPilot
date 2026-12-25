package domain

import (
	"context"
	"time"
)

// OAuthApp is the platform application PostPilot connects accounts with. It comes from configuration only.
type OAuthApp struct {
	ClientID     string
	ClientSecret string
	RedirectURI  string
}

// AuthRequest is what one connect attempt adds to the platform's consent URL.
type AuthRequest struct {
	State         string
	CodeChallenge string // PKCE S256 challenge; adapters of platforms without PKCE ignore it
}

// ConnectGrant is what the platform returned for an authorization code.
type ConnectGrant struct {
	AccessToken string

	// For platforms whose access tokens expire; ListAccounts copies them to the accounts they belong to.
	RefreshToken     string
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
}

// ConnectableAccount is one account (a Page, a channel) the grant can publish to.
type ConnectableAccount struct {
	ExternalID  string
	Name        string
	Category    string
	AccessToken string

	// Set by adapters that implement TokenRefresher; zero values mean the access token does not expire.
	RefreshToken     string
	ExpiresAt        time.Time
	RefreshExpiresAt time.Time
}

// ConnectListing is every account a grant covers. AccountID and AccountName identify who granted access; they are
// empty when the platform could not tell.
type ConnectListing struct {
	AccountID   string
	AccountName string
	Accounts    []ConnectableAccount
}

// ConnectorPort is an optional adapter capability: connect accounts through the platform's OAuth consent.
//
// Errors must never wrap or quote a provider or transport error: those can hold the client secret, the code or a
// token inside a URL. Return a ConnectError with a sentence written by the adapter.
type ConnectorPort interface {
	// AuthURL returns the consent page URL.
	AuthURL(app OAuthApp, req AuthRequest) string

	// Exchange trades an authorization code for a grant.
	Exchange(ctx context.Context, app OAuthApp, code, codeVerifier string) (*ConnectGrant, error)

	// ListAccounts returns the accounts the grant can publish to.
	ListAccounts(ctx context.Context, app OAuthApp, grant ConnectGrant) (*ConnectListing, error)
}

// RefusalExplainer is an optional capability of a ConnectorPort: say why the platform sent a person back without a code.
// code is the platform's word for it. It comes out of an address, so the sentence never repeats it.
type RefusalExplainer interface {
	ExplainRefusal(code string) string
}

// ConnectError is a connect failure whose text is safe to show to the user.
type ConnectError struct{ Message string }

func (e *ConnectError) Error() string { return e.Message }
