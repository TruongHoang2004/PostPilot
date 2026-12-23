package facebook

import (
	"context"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

var _ domain.ConnectorPort = (*PublisherAdapter)(nil)

// AuthURL returns the Facebook login dialog with Page permissions. Facebook Login needs no PKCE here: the code is
// exchanged with the app secret.
func (a *PublisherAdapter) AuthURL(app domain.OAuthApp, req domain.AuthRequest) string {
	return a.client.BuildOAuthLoginURL(app.ClientID, app.RedirectURI, req.State)
}

// Exchange trades the code for a short-lived user token.
func (a *PublisherAdapter) Exchange(ctx context.Context, app domain.OAuthApp, code, _ string) (*domain.ConnectGrant, error) {
	token, err := a.client.ExchangeCodeForUserToken(ctx, app.ClientID, app.ClientSecret, app.RedirectURI, code)
	if err != nil {
		return nil, &domain.ConnectError{Message: "Facebook token exchange failed; verify app configuration and reconnect"}
	}
	return &domain.ConnectGrant{AccessToken: token}, nil
}

// ListAccounts returns the Pages the Facebook user manages, with their permanent Page tokens. Without a configured
// app the given user token is used as it is.
func (a *PublisherAdapter) ListAccounts(ctx context.Context, app domain.OAuthApp, grant domain.ConnectGrant) (*domain.ConnectListing, error) {
	userToken := grant.AccessToken
	if app.ClientID != "" && app.ClientSecret != "" {
		long, err := a.client.ExchangeShortToLongLivedUserToken(ctx, app.ClientID, app.ClientSecret, userToken)
		if err != nil {
			return nil, &domain.ConnectError{Message: "Facebook token exchange failed; verify the app configuration and reconnect"}
		}
		userToken = long
	}

	listing := &domain.ConnectListing{}
	// Best effort: not knowing the account must not block connecting its Pages.
	if id, name, err := a.client.FetchAccount(ctx, userToken); err == nil {
		listing.AccountID, listing.AccountName = id, name
	}

	pages, err := a.client.FetchManagedPages(ctx, userToken)
	if err != nil {
		return nil, &domain.ConnectError{Message: "cannot load Facebook Pages; reconnect and verify Page permissions"}
	}
	for _, p := range pages {
		listing.Accounts = append(listing.Accounts, domain.ConnectableAccount{
			ExternalID: p.PageID, Name: p.PageName, Category: p.Category, AccessToken: p.AccessToken,
		})
	}
	return listing, nil
}
