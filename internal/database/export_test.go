package database

import (
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// AgePosts lets time pass for the posts and files of a workspace, as the SQL in runs_contract_test.go does for PostgreSQL.
func (m *InMemoryStore) AgePosts(orgID string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, a := range m.media {
		if a.OrganizationID == orgID {
			a.CreatedAt = a.CreatedAt.Add(-d)
		}
	}
	for _, p := range m.posts {
		if p.OrganizationID != orgID {
			continue
		}
		p.UpdatedAt, p.ScheduledAt = p.UpdatedAt.Add(-d), p.ScheduledAt.Add(-d)
		for _, t := range []**time.Time{&p.NextRetryAt, &p.ReviewedAt} {
			if *t != nil {
				earlier := (*t).Add(-d)
				*t = &earlier
			}
		}
		if a := m.awaiting[p.ID]; a != nil {
			a.since, a.nextPoll = a.since.Add(-d), a.nextPoll.Add(-d)
		}
	}
}

// ForcePost overwrites a post, also in ways no operation allows.
func (m *InMemoryStore) ForcePost(id string, change func(*domain.Post)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.posts[id]
	change(p)
	if p.Status != domain.PostStatusAwaitingPlatform {
		delete(m.awaiting, id)
	} else if m.awaiting[id] == nil {
		now := time.Now().UTC()
		m.awaiting[id] = &awaiting{since: now, nextPoll: now}
	}
}

// Awaiting returns how long the post has waited for its platform and when the next question is due.
func (m *InMemoryStore) Awaiting(id string) (waited, next time.Duration, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.awaiting[id]
	if a == nil {
		return 0, 0, false
	}
	return time.Since(a.since), time.Until(a.nextPoll), true
}
