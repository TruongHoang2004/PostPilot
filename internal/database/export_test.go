package database

import (
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// AgePosts lets time pass for the posts of a workspace, as the SQL in runs_contract_test.go does for PostgreSQL.
func (m *InMemoryStore) AgePosts(orgID string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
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
	}
}

// ForcePost overwrites a post, also in ways no operation allows.
func (m *InMemoryStore) ForcePost(id string, change func(*domain.Post)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(m.posts[id])
}
