package domain

import (
	"net/http"
	"time"
)

// ErrorCodeLimited is the stored error code of a post whose platform has refused it because of a Limit.
const ErrorCodeLimited = http.StatusTooManyRequests

// LimitScope says who has to wait for a platform.
type LimitScope int

const (
	LimitChannel  LimitScope = iota + 1 // this account
	LimitPlatform                       // PostPilot's application at the platform, so every workspace
)

// Limit is what a platform says when it takes no further publication for now.
type Limit struct {
	Scope LimitScope
	// Wait is the time until a new try makes sense. The adapter takes it from Retry-After, from the moment a quota starts
	// again, or from what it knows about the platform.
	Wait time.Duration
}

// LimitedError is an optional part of a PublisherError, of adapters that declare HasLimits. Without a limit, IsRetryable
// decides alone.
type LimitedError interface {
	PublisherLimit() (Limit, bool)
}

// SharedQuota is an optional adapter capability: all workspaces share a quota, and one of them may use only a part.
type SharedQuota interface {
	// WorkspaceShare returns how many publications a workspace may start in the present period, the name of the period and
	// its end.
	WorkspaceShare(now time.Time) (publications int, period string, ends time.Time)
}

// Due is when the post should have been published: at its time, or when it was approved after that.
func (p *Post) Due() time.Time {
	if p.ReviewedAt != nil && p.ReviewedAt.After(p.ScheduledAt) {
		return *p.ReviewedAt
	}
	return p.ScheduledAt
}

// WaitingUntil is when PostPilot tries a post again that its platform does not take for now; nil: the post does not wait
// for that. Such a post is FAILED only in the database: nobody has to do anything about it.
func (p *Post) WaitingUntil() *time.Time {
	if p.Status != PostStatusFailed || p.LastErrorCode != ErrorCodeLimited {
		return nil
	}
	return p.NextRetryAt
}
