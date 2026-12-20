package domain

import "time"

// OAuth token kinds issued by the MCP connector authorization server.
const (
	OAuthTokenAccess  = "access"
	OAuthTokenRefresh = "refresh"
)

// OAuthClient is a dynamically registered public OAuth client (e.g. Claude). It is not stored:
// the client id carries this metadata, signed by the server.
type OAuthClient struct {
	ID           string   `json:"-"`
	ClientName   string   `json:"n"`
	RedirectURIs []string `json:"r"`
	IssuedAt     int64    `json:"t"`
	Nonce        string   `json:"x"` // makes every registration's id unique
}

// OAuthCode is a single-use authorization code, stored by hash.
type OAuthCode struct {
	Hash           string
	ClientID       string
	UserID         string
	OrganizationID string
	RedirectURI    string
	CodeChallenge  string // PKCE S256 challenge
	Resource       string
	ExpiresAt      time.Time
}

// OAuthToken is an access or refresh token, stored by hash and bound to one client, user,
// organization and resource (audience).
type OAuthToken struct {
	Hash           string
	Kind           string
	ClientID       string
	UserID         string
	OrganizationID string
	Resource       string
	ExpiresAt      time.Time
}
