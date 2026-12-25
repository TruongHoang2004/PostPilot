package database

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// Upload ticket storage. Like the OAuth tables, a ticket is redeemed before any tenant exists, so
// user and organization ids are explicit. Tickets are only stored and queried by hash.

var (
	ErrUploadTicketInvalid = errors.New("upload ticket not found")
	ErrUploadTicketExpired = errors.New("upload ticket expired")
	ErrUploadTicketUsed    = errors.New("upload ticket already used")
)

// uploadTicketRetention keeps refused tickets explainable (expired/used) for a while.
const uploadTicketRetention = 24 * time.Hour

func (s *PostgresStore) CreateUploadTicket(ctx context.Context, t *domain.UploadTicket) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM upload_tickets WHERE expires_at<$1", time.Now().Add(-uploadTicketRetention)); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx,
		"INSERT INTO upload_tickets(ticket_hash,user_id,organization_id,file_name,mime_type,file_size_bytes,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)",
		t.Hash, t.UserID, t.OrganizationID, t.FileName, t.MimeType, t.FileSizeBytes, t.ExpiresAt)
	return err
}

func (s *PostgresStore) ConsumeUploadTicket(ctx context.Context, hash string) (*domain.UploadTicket, error) {
	t := domain.UploadTicket{Hash: hash}
	// One conditional UPDATE: of two concurrent requests only one can match used_at IS NULL.
	err := s.db.QueryRowContext(ctx,
		"UPDATE upload_tickets SET used_at=NOW() WHERE ticket_hash=$1 AND used_at IS NULL AND expires_at>NOW() RETURNING user_id::text, organization_id::text, file_name, mime_type, file_size_bytes",
		hash).Scan(&t.UserID, &t.OrganizationID, &t.FileName, &t.MimeType, &t.FileSizeBytes)
	if err == nil {
		return &t, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var state string
	err = s.db.QueryRowContext(ctx, "SELECT CASE WHEN used_at IS NOT NULL THEN 'used' ELSE 'expired' END FROM upload_tickets WHERE ticket_hash=$1", hash).Scan(&state)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrUploadTicketInvalid
	case err != nil:
		return nil, err
	case state == "used":
		return nil, ErrUploadTicketUsed
	}
	return nil, ErrUploadTicketExpired
}

type memUploadTicket struct {
	domain.UploadTicket
	used bool
}

// memUploadTickets is the in-memory twin of upload_tickets, with its own lock.
type memUploadTickets struct {
	mu   sync.Mutex
	rows map[string]*memUploadTicket
}

func (m *InMemoryStore) CreateUploadTicket(ctx context.Context, t *domain.UploadTicket) error {
	m.uploadTickets.mu.Lock()
	defer m.uploadTickets.mu.Unlock()
	if m.uploadTickets.rows == nil {
		m.uploadTickets.rows = map[string]*memUploadTicket{}
	}
	cutoff := time.Now().Add(-uploadTicketRetention)
	for k, v := range m.uploadTickets.rows {
		if v.ExpiresAt.Before(cutoff) {
			delete(m.uploadTickets.rows, k)
		}
	}
	m.uploadTickets.rows[t.Hash] = &memUploadTicket{UploadTicket: *t}
	return nil
}

func (m *InMemoryStore) ConsumeUploadTicket(ctx context.Context, hash string) (*domain.UploadTicket, error) {
	m.uploadTickets.mu.Lock()
	defer m.uploadTickets.mu.Unlock()
	row, ok := m.uploadTickets.rows[hash]
	switch {
	case !ok:
		return nil, ErrUploadTicketInvalid
	case row.used:
		return nil, ErrUploadTicketUsed
	case !row.ExpiresAt.After(time.Now()):
		return nil, ErrUploadTicketExpired
	}
	row.used = true
	t := row.UploadTicket
	return &t, nil
}
