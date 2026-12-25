package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/TruongHoang2004/PostPilot/internal/database"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
	"github.com/TruongHoang2004/PostPilot/internal/infra/storage"
	"github.com/TruongHoang2004/PostPilot/internal/mediatype"
)

// Ticket uploads let an AI client send a local file with curl (docs/MCP_SERVER.md). The ticket appears
// in the chat, so it is worth little if leaked: one upload of one declared file into one workspace.

const (
	ticketUploadPath     = "/api/v1/media/ticket-upload"
	uploadTicketTTL      = 10 * time.Minute
	uploadTicketPrefix   = "upl_"
	ticketUploadMaxBytes = 99_000_000 // Cloudflare refuses request bodies over 100 MB
	ticketUploadTimeout  = 15 * time.Minute
	ticketCleanupTimeout = 5 * time.Second
	maxUploadNameLen     = 200
)

const newTicketHint = " Call request_upload again, then retry with the new ticket."

func uploadError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, map[string]any{"code": code, "error": message})
}

// uploadFileName reduces a client path (Windows or POSIX) to a safe base name.
func uploadFileName(raw string) (string, bool) {
	name := strings.TrimSpace(raw[strings.LastIndexAny(raw, `/\`)+1:])
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxUploadNameLen || strings.ContainsFunc(name, unicode.IsControl) {
		return "", false
	}
	return name, true
}

// handleCreateUploadTicket issues a single-use ticket for one declared file.
func (s *Server) handleCreateUploadTicket(w http.ResponseWriter, r *http.Request) {
	if s.cfg.PublicAPIURL == "" || !s.s3.Configured() {
		uploadError(w, http.StatusServiceUnavailable, "upload_unavailable", "ticket uploads are not configured on this server")
		return
	}
	var req struct {
		FileName      string `json:"file_name"`
		FileSizeBytes int64  `json:"file_size_bytes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		uploadError(w, http.StatusBadRequest, "invalid_request", "file_name and an integer file_size_bytes are required")
		return
	}
	name, ok := uploadFileName(req.FileName)
	if !ok {
		uploadError(w, http.StatusBadRequest, "invalid_file_name", "file_name must be a file name of at most 200 characters")
		return
	}
	mimeType, ok := mediatype.FromName(name)
	if !ok {
		uploadError(w, http.StatusBadRequest, "unsupported_type", "unsupported file type "+filepath.Ext(name)+"; accepted: "+mediatype.Accepted)
		return
	}
	if req.FileSizeBytes <= 0 {
		uploadError(w, http.StatusBadRequest, "invalid_size", "file_size_bytes must be the exact, non-zero file size")
		return
	}
	if req.FileSizeBytes > ticketUploadMaxBytes {
		uploadError(w, http.StatusRequestEntityTooLarge, "file_too_large", "the file is larger than the 99000000 byte limit; compress it or make it shorter first")
		return
	}

	tc := domain.TenantFromContext(r.Context())
	secret := uploadTicketPrefix + randomToken(32)
	ticket := &domain.UploadTicket{
		Hash: hashToken(secret), UserID: tc.UserID, OrganizationID: tc.OrganizationID,
		FileName: name, MimeType: mimeType, FileSizeBytes: req.FileSizeBytes, ExpiresAt: time.Now().Add(uploadTicketTTL).UTC(),
	}
	if err := s.store.CreateUploadTicket(r.Context(), ticket); err != nil {
		s.logger.Error("Create upload ticket failed", "error", err)
		uploadError(w, http.StatusInternalServerError, "internal_error", "could not create an upload ticket")
		return
	}
	uploadURL := s.cfg.PublicAPIURL + ticketUploadPath
	// -g keeps curl from expanding [] and {} in file names.
	command := `curl.exe -sS -g --max-time 900 -T "FILE_PATH" -H "Authorization: Bearer ` + secret + `" "` + uploadURL + `"`
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"upload_url": uploadURL,
		"method":     http.MethodPut,
		"ticket":     secret,
		"expires_at": ticket.ExpiresAt.Format(time.RFC3339),
		"mime_type":  mimeType,
		"command":    command,
		"next":       "Replace FILE_PATH with the full local path and run the command (on macOS or Linux use curl instead of curl.exe). It prints JSON with public_url. The ticket works once: after any failure call request_upload again.",
	})
}

// handleTicketUpload receives the raw file (curl -T) and streams it to object storage as it arrives.
func (s *Server) handleTicketUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		uploadError(w, http.StatusMethodNotAllowed, "method_not_allowed", "send the file with PUT (curl -T)")
		return
	}
	if !s.s3.Configured() {
		uploadError(w, http.StatusServiceUnavailable, "upload_unavailable", "object storage is not configured")
		return
	}
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	ticket, err := s.store.ConsumeUploadTicket(r.Context(), hashToken(strings.TrimSpace(secret)))
	switch {
	case errors.Is(err, database.ErrUploadTicketExpired):
		uploadError(w, http.StatusUnauthorized, "ticket_expired", "The upload ticket expired after 10 minutes."+newTicketHint)
		return
	case errors.Is(err, database.ErrUploadTicketUsed):
		uploadError(w, http.StatusUnauthorized, "ticket_used", "The upload ticket was already used."+newTicketHint)
		return
	case errors.Is(err, database.ErrUploadTicketInvalid):
		uploadError(w, http.StatusUnauthorized, "ticket_invalid", "The upload ticket is not valid; check the Authorization header."+newTicketHint)
		return
	case err != nil:
		s.logger.Error("Upload ticket lookup failed", "error", err)
		uploadError(w, http.StatusServiceUnavailable, "internal_error", "could not check the upload ticket; try again later")
		return
	}
	// The ticket is spent from here on. The user must still be an active author of the workspace.
	ctx, ok := s.ticketTenant(r.Context(), ticket)
	if !ok {
		uploadError(w, http.StatusForbidden, "forbidden", "the ticket's user can no longer upload to this workspace")
		return
	}
	s.author(func(w http.ResponseWriter, r *http.Request) { s.receiveTicketUpload(w, r, ticket) })(w, r.WithContext(ctx))
}

// ticketTenant rebuilds the tenant context of the user the ticket was issued to.
func (s *Server) ticketTenant(ctx context.Context, t *domain.UploadTicket) (context.Context, bool) {
	user, err := s.store.GetUserByID(ctx, t.UserID)
	if err != nil || user == nil || !user.IsActive {
		return nil, false
	}
	members, err := s.store.ListOrganizationMembers(ctx, t.OrganizationID)
	if err != nil {
		return nil, false
	}
	for _, m := range members {
		if m.UserID == user.ID {
			return domain.WithTenantContext(ctx, &domain.TenantContext{UserID: user.ID, UserEmail: user.Email, OrganizationID: t.OrganizationID,
				OrgRole: m.OrgRole, ChannelPermissions: make(map[string]domain.GroupRole)}), true
		}
	}
	return nil, false
}

func (s *Server) receiveTicketUpload(w http.ResponseWriter, r *http.Request, ticket *domain.UploadTicket) {
	// ContentLength is -1 when a proxy re-chunks the body; PutStream then enforces the size itself.
	if r.ContentLength >= 0 && r.ContentLength != ticket.FileSizeBytes {
		uploadError(w, http.StatusBadRequest, "size_mismatch", "The file size differs from the declared file_size_bytes."+newTicketHint)
		return
	}
	// The server-wide timeouts (30s read, 90s write) are too short for a slow uplink.
	rc := http.NewResponseController(w)
	deadline := time.Now().Add(ticketUploadTimeout)
	if err := errors.Join(rc.SetReadDeadline(deadline), rc.SetWriteDeadline(deadline.Add(2*time.Minute))); err != nil {
		s.logger.Warn("Cannot extend upload deadlines", "error", err)
	}

	interrupted := func(err error) {
		s.logger.Warn("Ticket upload interrupted", "error", err)
		uploadError(w, http.StatusBadRequest, "upload_interrupted", "The connection dropped or timed out before the whole file arrived. Nothing was saved."+newTicketHint)
	}
	head := make([]byte, min(int64(mediatype.HeadSize), ticket.FileSizeBytes))
	if _, err := io.ReadFull(r.Body, head); err != nil {
		interrupted(err)
		return
	}
	if err := mediatype.CheckContent(head, ticket.MimeType); err != nil {
		uploadError(w, http.StatusUnsupportedMediaType, "type_mismatch", err.Error())
		return
	}

	target, err := s.s3.GeneratePresignedPutURL(ticket.FileName, int(ticketUploadTimeout.Seconds()))
	if err != nil {
		s.logger.Error("Presign ticket upload failed", "error", err)
		uploadError(w, http.StatusInternalServerError, "internal_error", "could not prepare the upload."+newTicketHint)
		return
	}
	err = s.s3.PutStream(r.Context(), target, ticket.MimeType, io.MultiReader(bytes.NewReader(head), r.Body), ticket.FileSizeBytes)
	var srcErr *storage.SourceError
	switch {
	case errors.Is(err, storage.ErrBodySize):
		uploadError(w, http.StatusBadRequest, "size_mismatch", "The file size differs from the declared file_size_bytes. Nothing was saved."+newTicketHint)
		return
	case errors.As(err, &srcErr):
		interrupted(err)
		return
	case err != nil:
		// Storage may have kept the object even though its confirmation was lost.
		s.logger.Error("Ticket upload to object storage failed", "error", err)
		s.discardUpload(r.Context(), target.StorageKey)
		uploadError(w, http.StatusBadGateway, "storage_failed", "Media storage failed, so the file was not saved."+newTicketHint)
		return
	}

	asset, err := s.store.CreateMediaAsset(r.Context(), &domain.MediaAsset{FileName: ticket.FileName, StorageKey: target.StorageKey,
		PublicURL: target.PublicURL, MimeType: ticket.MimeType, FileSizeBytes: ticket.FileSizeBytes})
	if err != nil {
		s.logger.Error("Save ticket upload metadata failed", "error", err)
		s.discardUpload(r.Context(), target.StorageKey)
		uploadError(w, http.StatusInternalServerError, "metadata_failed", "The file could not be registered, so it was not saved."+newTicketHint)
		return
	}
	hint := "IMAGE (or ALBUM with several images)"
	if asset.IsVideo() {
		hint = "VIDEO or REEL"
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"public_url": asset.PublicURL, "media_asset_id": asset.ID, "file_name": asset.FileName,
		"mime_type": asset.MimeType, "file_size": asset.FileSizeBytes,
		"next": "Pass public_url in media_urls with media_type " + hint + ".",
	})
}

// discardUpload is a best-effort delete of an object that has no media asset. It also runs when the
// client has already gone away.
func (s *Server) discardUpload(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ticketCleanupTimeout)
	defer cancel()
	if err := s.s3.Delete(ctx, key); err != nil {
		s.logger.Error("Uploaded object may be orphaned", "storage_key", key, "error", err)
	}
}
