package domain

import "time"

// PlatformType identifies the social platform of a publishing Channel.
type PlatformType string

const (
	PlatformFacebook PlatformType = "FACEBOOK"
	PlatformLinkedIn PlatformType = "LINKEDIN"
	PlatformTwitter  PlatformType = "TWITTER"
	PlatformTikTok   PlatformType = "TIKTOK"
	PlatformYouTube  PlatformType = "YOUTUBE"
)

// NormalizePlatform normalizes the platform identifier, defaulting to FACEBOOK if empty.
func NormalizePlatform(p PlatformType) PlatformType {
	if p == "" {
		return PlatformFacebook
	}
	return p
}

// Channel token and credential status constants.
const (
	TokenStatusActive      = "ACTIVE"
	TokenStatusExpired     = "EXPIRED"
	TokenStatusRevoked     = "REVOKED"
	TokenStatusRateLimited = "RATE_LIMITED"
)

// RateLimitUsage represents current API usage levels of a channel (0-100%).
type RateLimitUsage struct {
	CallCount    int `json:"call_count"`
	TotalTime    int `json:"total_time"`
	TotalCPUTime int `json:"total_cputime"`
}

// MaxPercent returns the highest usage percentage across all rate limit metrics.
func (r RateLimitUsage) MaxPercent() int {
	m := r.CallCount
	if r.TotalTime > m {
		m = r.TotalTime
	}
	if r.TotalCPUTime > m {
		m = r.TotalCPUTime
	}
	return m
}

// Channel is the Domain entity representing a publishing target (social media account)
// agnostic of the underlying platform (Facebook Page, LinkedIn Org, X Account, TikTok Profile, etc.).
type Channel struct {
	ID                   string       `json:"id"`
	OrganizationID       string       `json:"organization_id"`
	Platform             PlatformType `json:"platform"`
	ExternalID           string       `json:"external_id"`
	Name                 string       `json:"name"`
	Category             string       `json:"category"`
	EncryptedAccessToken string       `json:"-"` // Never serialized in API responses
	// EncryptedRefreshToken is "" for channels whose access token does not expire (every Facebook Page).
	EncryptedRefreshToken string     `json:"-"`
	RefreshTokenExpiresAt *time.Time `json:"-"`
	MaskedToken           string     `json:"masked_token,omitempty"`
	ConnectionID          string     `json:"connection_id,omitempty"`
	ConnectedAccountID    string     `json:"connected_account_id,omitempty"` // read-only: platform account (Facebook user) of the connection
	ConnectedAccountName  string     `json:"connected_account_name,omitempty"`
	ConnectedByUserID     string     `json:"connected_by_user_id,omitempty"` // PostPilot user who did it
	TokenStatus           string     `json:"token_status"`
	TokenExpiresAt        *time.Time `json:"-"` // access token; a refreshed token expiring within hours is no warning
	LastCheckedAt         *time.Time `json:"last_checked_at,omitempty"`
	RateLimitCallCount    int        `json:"rate_limit_call_count"`
	RateLimitTotalTime    int        `json:"rate_limit_total_time"`
	RateLimitTotalCPU     int        `json:"rate_limit_total_cputime"`
	GroupIDs              []string   `json:"group_ids,omitempty"`
	GroupNames            []string   `json:"group_names,omitempty"`
	IsActive              bool       `json:"is_active"`
	CreatedAt             time.Time  `json:"created_at"`
	UpdatedAt             time.Time  `json:"updated_at"`
}

// RateLimitUsage returns the RateLimitUsage value object for the Channel.
func (c *Channel) RateLimitUsage() RateLimitUsage {
	return RateLimitUsage{
		CallCount:    c.RateLimitCallCount,
		TotalTime:    c.RateLimitTotalTime,
		TotalCPUTime: c.RateLimitTotalCPU,
	}
}

// MaxRateLimitUsage returns the maximum API usage percentage for the Channel.
func (c *Channel) MaxRateLimitUsage() int {
	return c.RateLimitUsage().MaxPercent()
}

// IsUsable checks if the channel is active and has valid credentials for publishing.
func (c *Channel) IsUsable() bool {
	if !c.IsActive {
		return false
	}
	return c.TokenStatus != TokenStatusExpired && c.TokenStatus != TokenStatusRevoked
}

// HasRefreshToken reports whether the channel's access token expires and can be refreshed.
func (c *Channel) HasRefreshToken() bool {
	return c.EncryptedRefreshToken != ""
}

// RateLimitKey names the channel in the usage cache. Pages keep the key they had before there were other platforms, whose
// account ids could be the same.
func (c *Channel) RateLimitKey() string {
	if NormalizePlatform(c.Platform) == PlatformFacebook {
		return c.ExternalID
	}
	return string(c.Platform) + ":" + c.ExternalID
}

// ChannelConnection is the platform account (e.g. a Facebook user) a workspace used to connect Pages.
type ChannelConnection struct {
	ID                string       `json:"id"`
	OrganizationID    string       `json:"organization_id"`
	Platform          PlatformType `json:"platform"`
	AccountID         string       `json:"account_id"`
	AccountName       string       `json:"account_name"`
	ConnectedByUserID string       `json:"connected_by_user_id,omitempty"`
	ConnectedByName   string       `json:"connected_by_name,omitempty"` // PostPilot user
	PageCount         int          `json:"page_count"`
	ActivePageCount   int          `json:"active_page_count"`
	ExpiredPageCount  int          `json:"expired_page_count"`
	PageNames         []string     `json:"page_names"`
	Status            string       `json:"status"` // HEALTHY, DEGRADED (some Pages expired), EXPIRED (all expired), NO_PAGES
	CreatedAt         time.Time    `json:"created_at"`
	UpdatedAt         time.Time    `json:"updated_at"`
}

// ConnectionStatus summarises a connection from the token state of its Pages.
func ConnectionStatus(total, expired int) string {
	switch {
	case total == 0:
		return "NO_PAGES"
	case expired == 0:
		return "HEALTHY"
	case expired == total:
		return "EXPIRED"
	default:
		return "DEGRADED"
	}
}
