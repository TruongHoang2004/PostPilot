package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TruongHoang2004/PostPilot/internal/crypto"
	"github.com/TruongHoang2004/PostPilot/internal/domain"
)

// handleAuthRegister creates a new user account, provisions an initial organization, and returns a signed JWT.
func (s *Server) handleAuthRegister(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		FullName string `json:"full_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if strings.HasSuffix(req.Email, "@facebook.invalid") {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "this email domain is reserved"})
		return
	}
	if req.Email == "" || !strings.Contains(req.Email, "@") || len(req.Password) < 12 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "valid email and password of at least 12 characters are required"})
		return
	}

	hashedPassword, err := crypto.HashPassword(req.Password)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to hash password"})
		return
	}

	userEntity := &domain.User{
		Email:        req.Email,
		PasswordHash: hashedPassword,
		FullName:     req.FullName,
		IsActive:     true,
	}

	if existing, _ := s.store.GetUserByEmail(ctx, req.Email); existing != nil {
		writeJSON(w, 409, map[string]any{"error": "email already registered"})
		return
	}
	orgName := strings.TrimSpace(req.FullName)
	if orgName == "" {
		orgName = "My Workspace"
	} else {
		orgName += "'s Team"
	}
	createdUser, createdOrg, err := s.store.RegisterAccount(ctx, userEntity, orgName)
	if err != nil {
		writeJSON(w, 503, map[string]any{"error": "cannot provision account and workspace; please retry"})
		return
	}

	claims := crypto.JWTClaims{
		UserID:         createdUser.ID,
		Email:          createdUser.Email,
		OrganizationID: createdOrg.ID,
		OrgRole:        string(domain.OrgRoleOwner),
		Exp:            time.Now().Add(7 * 24 * time.Hour).Unix(),
		Iat:            time.Now().Unix(),
	}

	token, err := crypto.SignJWT(claims, s.cfg.APIAdminKey)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to sign jwt token"})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"token":        token,
		"user":         createdUser,
		"organization": createdOrg,
	})
}

// handleAuthLogin verifies user credentials and issues an authenticated JWT token.
func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	user, err := s.store.GetUserByEmail(ctx, strings.ToLower(strings.TrimSpace(req.Email)))
	if err != nil || user == nil || !user.IsActive {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid email or password"})
		return
	}

	if !crypto.VerifyPassword(req.Password, user.PasswordHash) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid email or password"})
		return
	}

	token, orgs, status, msg := s.issueSession(ctx, user)
	if msg != "" {
		writeJSON(w, status, map[string]any{"error": msg})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"token":         token,
		"user":          user,
		"organizations": orgs,
	})
}

// issueSession signs a JWT scoped to the user's primary workspace. On failure it returns an HTTP status and message.
func (s *Server) issueSession(ctx context.Context, user *domain.User) (token string, orgs []domain.Organization, status int, msg string) {
	orgs, err := s.store.ListUserOrganizations(ctx, user.ID)
	if err != nil {
		return "", nil, http.StatusInternalServerError, "failed to list organizations"
	}
	primaryOrgID := ""
	primaryRole := domain.OrgRoleMember
	if len(orgs) > 0 {
		primaryOrgID = orgs[0].ID
		members, _ := s.store.ListOrganizationMembers(ctx, primaryOrgID)
		for _, m := range members {
			if m.UserID == user.ID {
				primaryRole = m.OrgRole
				break
			}
		}
	}
	if primaryOrgID == "" {
		return "", nil, 403, "account has no workspace; contact administrator"
	}
	token, err = crypto.SignJWT(crypto.JWTClaims{
		UserID:         user.ID,
		Email:          user.Email,
		OrganizationID: primaryOrgID,
		OrgRole:        string(primaryRole),
		Exp:            time.Now().Add(7 * 24 * time.Hour).Unix(),
		Iat:            time.Now().Unix(),
	}, s.cfg.APIAdminKey)
	if err != nil {
		return "", nil, http.StatusInternalServerError, "failed to sign jwt token"
	}
	return token, orgs, 0, ""
}

// handleAuthMe returns current authenticated identity, scoped organization, and member details.
func (s *Server) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)

	user, err := s.store.GetUserByID(ctx, tc.UserID)
	if err != nil || user == nil {
		writeJSON(w, 401, map[string]any{"error": "account unavailable"})
		return
	}
	org, err := s.store.GetOrganizationByID(ctx, tc.OrganizationID)
	if err != nil || org == nil {
		writeJSON(w, 503, map[string]any{"error": "workspace unavailable"})
		return
	}

	var member *domain.OrganizationMember
	members, err := s.store.ListOrganizationMembers(ctx, tc.OrganizationID)
	if err == nil {
		for _, m := range members {
			if m.UserID == tc.UserID {
				member = &m
				break
			}
		}
	}

	if member == nil {
		writeJSON(w, 403, map[string]any{"error": "organization membership required"})
		return
	}
	channelRoles := make(map[string]domain.GroupRole)
	channels, err := s.store.ListChannels(ctx)
	if err != nil {
		writeJSON(w, 503, map[string]any{"error": "unable to load channel permissions"})
		return
	}
	for _, ch := range channels {
		if role, ok := s.resolveChannelPermission(ctx, ch.ID); ok {
			channelRoles[ch.ID] = role
		}
	}

	linked, _ := s.store.UserHasIdentity(ctx, user.ID, "facebook")
	writeJSON(w, http.StatusOK, map[string]any{
		"user":            user,
		"organization":    org,
		"member":          member,
		"channel_roles":   channelRoles,
		"facebook_linked": linked,
	})
}

// handleListOrganizations returns all organizations accessible to the authenticated user.
func (s *Server) handleListOrganizations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)

	orgs, err := s.store.ListUserOrganizations(ctx, tc.UserID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"organizations": orgs,
	})
}

// handleCreateOrganization provisions a new organization with the current user as OWNER.
func (s *Server) handleCreateOrganization(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)

	var req struct {
		Name string `json:"name"`
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "name is required"})
		return
	}
	if req.Slug == "" {
		req.Slug = generateSlug(req.Name)
	}

	org, err := s.store.CreateOrganization(ctx, &domain.Organization{
		Name: req.Name,
		Slug: req.Slug,
	}, tc.UserID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusCreated, org)
}

// handleListOrganizationMembers lists all members of the specified organization.
func (s *Server) handleListOrganizationMembers(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	orgID := r.PathValue("id")
	if orgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "organization id is required"})
		return
	}

	if tc := domain.TenantFromContext(ctx); tc.OrganizationID != orgID {
		writeJSON(w, 403, map[string]any{"error": "organization mismatch"})
		return
	}
	members, err := s.store.ListOrganizationMembers(ctx, orgID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"members": members,
	})
}

// handleAddOrganizationMember adds or invites a user to the organization.
func (s *Server) handleAddOrganizationMember(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)
	orgID := r.PathValue("id")
	if orgID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "organization id is required"})
		return
	}

	if tc.OrganizationID != orgID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "organization mismatch"})
		return
	}

	var req struct {
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Email == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "email is required"})
		return
	}
	role := domain.OrgRole(strings.ToUpper(strings.TrimSpace(req.Role)))
	if role != domain.OrgRoleOwner && role != domain.OrgRoleAdmin && role != domain.OrgRoleMember {
		role = domain.OrgRoleMember
	}

	existingUser, err := s.store.GetUserByEmail(ctx, req.Email)
	var current domain.OrgRole
	if err == nil && existingUser != nil {
		member, lerr := s.findMember(ctx, orgID, existingUser.ID)
		if lerr != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unable to verify membership"})
			return
		}
		if member != nil {
			current = member.OrgRole
		}
	}
	if !domain.CanChangeMembership(tc.OrgRole, current, role) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden: only an owner can grant or change the owner role"})
		return
	}
	if err == nil && existingUser != nil {
		member, err := s.store.AddOrganizationMember(ctx, &domain.OrganizationMember{
			OrganizationID: orgID,
			UserID:         existingUser.ID,
			OrgRole:        role,
		})
		if err != nil {
			writeMembershipError(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"message": "member added successfully",
			"member":  member,
		})
		return
	}

	token := generateRandomHex(16)
	invitation, err := s.store.CreateInvitation(ctx, &domain.OrganizationInvitation{
		OrganizationID: orgID,
		Email:          req.Email,
		OrgRole:        role,
		InvitedBy:      tc.UserID,
		TokenHash:      token,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{
		"message":    "invitation created successfully",
		"invitation": invitation,
		"token":      token,
	})
}

// handleRemoveOrganizationMember removes a user membership from the organization.
func (s *Server) handleRemoveOrganizationMember(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)
	orgID := r.PathValue("id")
	memberID := r.PathValue("memberId")

	if tc.OrganizationID != orgID {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "organization mismatch"})
		return
	}
	member, err := s.findMember(ctx, orgID, memberID)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unable to verify membership"})
		return
	}
	if member != nil && !domain.CanChangeMembership(tc.OrgRole, member.OrgRole, "") {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden: only an owner can remove an owner"})
		return
	}

	if err := s.store.RemoveOrganizationMember(ctx, orgID, memberID); err != nil {
		writeMembershipError(w, http.StatusBadRequest, err)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "member removed successfully",
	})
}

// handleAcceptInvitation processes an invitation token and links the user to the organization.
func (s *Server) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json body"})
		return
	}

	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "token is required"})
		return
	}

	invitation, err := s.store.GetInvitationByToken(ctx, req.Token)
	if err != nil || invitation == nil || !strings.EqualFold(invitation.Email, tc.UserEmail) {
		writeJSON(w, 403, map[string]any{"error": "invitation is invalid or belongs to a different email address"})
		return
	}

	member, err := s.store.AcceptInvitation(ctx, req.Token, tc.UserID)
	if err != nil {
		writeMembershipError(w, http.StatusBadRequest, fmt.Errorf("failed to accept invitation: %w", err))
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "invitation accepted successfully",
		"member":  member,
	})
}

// handleListAuditLogs returns compliance and audit logs for the current organization.
func (s *Server) handleListAuditLogs(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tc := domain.TenantFromContext(ctx)

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}

	logs, err := s.store.ListAuditLogs(ctx, tc.OrganizationID, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"audit_logs": logs,
	})
}

func generateSlug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var buf strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			buf.WriteRune(r)
		} else if r == ' ' || r == '-' || r == '_' {
			if buf.Len() > 0 && !strings.HasSuffix(buf.String(), "-") {
				buf.WriteRune('-')
			}
		}
	}
	res := strings.Trim(buf.String(), "-")
	if res == "" {
		res = "team-" + generateRandomHex(4)
	}
	return res
}

func generateRandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// handleClaimLegacyWorkspace transfers the seeded legacy workspace once, with operator proof.
func (s *Server) handleClaimLegacyWorkspace(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("X-Admin-Key")
	if len(s.cfg.APIAdminKey) < 32 || s.cfg.APIAdminKey == "dev-admin-secret-key-change-me" || subtle.ConstantTimeCompare([]byte(key), []byte(s.cfg.APIAdminKey)) != 1 {
		writeJSON(w, 403, map[string]any{"error": "valid server administrator key required"})
		return
	}
	tc := domain.TenantFromContext(r.Context())
	if err := s.store.ClaimLegacyWorkspace(r.Context(), tc.UserID); err != nil {
		writeJSON(w, 409, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"organization_id": domain.DefaultOrganizationID})
}

// findMember looks a member up by membership id or user id; nil means not a member.
func (s *Server) findMember(ctx context.Context, orgID, id string) (*domain.OrganizationMember, error) {
	members, err := s.store.ListOrganizationMembers(ctx, orgID)
	if err != nil {
		return nil, err
	}
	for i := range members {
		if members[i].ID == id || members[i].UserID == id {
			return &members[i], nil
		}
	}
	return nil, nil
}

func writeMembershipError(w http.ResponseWriter, status int, err error) {
	if errors.Is(err, domain.ErrLastOwner) {
		status = http.StatusConflict
	}
	writeJSON(w, status, map[string]any{"error": err.Error()})
}
