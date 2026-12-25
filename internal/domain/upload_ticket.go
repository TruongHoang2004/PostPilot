package domain

import "time"

// UploadTicket allows one upload of one declared file into one organization. It is stored by hash
// and is spent when the upload starts, whatever the outcome.
type UploadTicket struct {
	Hash           string
	UserID         string
	OrganizationID string
	FileName       string
	MimeType       string
	FileSizeBytes  int64
	ExpiresAt      time.Time
}
