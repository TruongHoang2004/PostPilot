package domain

import (
	"context"
	"errors"
	"time"
)

// TokenRefresher is an optional adapter capability: trade a refresh token for a new access token.
//
// An adapter must honour ctx and report ExpiresAt whenever the platform gives a lifetime. Errors follow the
// ConnectorPort rule: never wrap or quote a provider or transport error, which can hold a token or a secret.
type TokenRefresher interface {
	Refresh(ctx context.Context, app OAuthApp, refreshToken string) (*TokenGrant, error)
}

// AccessRevoker is an optional capability of a TokenRefresher: take back the access a person has given PostPilot. held is
// the last credential of a channel that is gone, so nobody else uses or replaces it any more. nil: the platform no longer
// accepts it. A platform that ends the whole access of the account also ends a connection made a moment ago; that channel
// then has to be connected once more. Errors follow the rule of TokenRefresher.
type AccessRevoker interface {
	Revoke(ctx context.Context, app OAuthApp, held TokenGrant) error
}

// TokenGrant is the platform's answer to a refresh, and what PostPilot holds of a channel.
type TokenGrant struct {
	AccessToken      string
	ExpiresAt        time.Time // zero = unknown: the token counts as due
	RefreshToken     string    // "" = not rotated; the stored one stays
	RefreshExpiresAt time.Time // zero = unknown or never
}

// ErrRefreshRejected means the platform says the refresh token no longer works. Only a reconnect helps.
var ErrRefreshRejected = errors.New("refresh token rejected by the platform")

// ErrChannelNotFound means the channel does not exist in the caller's organization.
var ErrChannelNotFound = errors.New("channel not found")

// ErrChannelBusy means that posts of the channel are being published or wait for the platform.
var ErrChannelBusy = errors.New("posts of this channel are on their way to the platform")

// ChannelCredential is the stored credential of one channel, still encrypted.
type ChannelCredential struct {
	ChannelID             string
	OrganizationID        string
	Platform              PlatformType
	ExternalID            string
	TokenStatus           string
	EncryptedAccessToken  string
	AccessExpiresAt       *time.Time
	EncryptedRefreshToken string
	RefreshExpiresAt      *time.Time
}

// CredentialAction is what to do with a credential that was read under its lock.
type CredentialAction int

const (
	CredentialKeep       CredentialAction = iota // write nothing
	CredentialReplace                            // store the new credential and mark the channel ACTIVE
	CredentialDisconnect                         // mark the channel EXPIRED
)

// CredentialChange is the outcome of one locked look at a credential. Credential is read for CredentialReplace only;
// of its fields the tokens and expiries are stored.
type CredentialChange struct {
	Action     CredentialAction
	Credential ChannelCredential
}
