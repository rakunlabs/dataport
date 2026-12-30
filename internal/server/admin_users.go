package server

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/store"
)

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9._@-]{2,64}$`)

type userRequest struct {
	Username    string   `json:"username"`
	DisplayName string   `json:"display_name"`
	Email       string   `json:"email"`
	Password    string   `json:"password"`
	Role        string   `json:"role"`
	Disabled    bool     `json:"disabled"`
	GroupIDs    []string `json:"group_ids"`
	// Service creates a user that cannot sign in, for schedules to run as.
	// It is ignored when an existing user is changed.
	Service bool `json:"service"`
}

func (req *userRequest) validate(creating bool) string {
	req.Username = strings.TrimSpace(req.Username)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))

	if req.Email != "" && (len(req.Email) > 254 || !strings.Contains(req.Email, "@")) {
		return "email is not valid"
	}

	if !usernamePattern.MatchString(req.Username) {
		return "username must be 2-64 characters of letters, digits and . _ @ -"
	}

	if req.Role != store.RoleAdmin && req.Role != store.RoleUser {
		return "role must be admin or user"
	}

	if req.Service {
		// Without an email single sign-on cannot link an account to it.
		if req.Role != store.RoleUser || req.Password != "" || req.Email != "" {
			return "a service user has the user role and no password or email"
		}

		return ""
	}

	if creating || req.Password != "" {
		if err := auth.ValidatePassword(req.Password); err != nil {
			return err.Error()
		}
	}

	return ""
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.store.ListUsers(r.Context())
	if err != nil {
		writeStoreError(w, err)

		return
	}

	writeJSON(w, http.StatusOK, users)
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !readJSON(w, r, &req) {
		return
	}

	if msg := req.validate(true); msg != "" {
		writeError(w, http.StatusBadRequest, msg)

		return
	}

	if req.Service {
		req.Password = auth.RandomPassword()
	}

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeStoreError(w, err)

		return
	}

	u := &store.User{
		Username: req.Username, DisplayName: req.DisplayName, Email: req.Email, PasswordHash: hash,
		Role: req.Role, Disabled: req.Disabled, GroupIDs: req.GroupIDs, Service: req.Service,
	}

	if err := s.store.CreateUser(r.Context(), u); err != nil {
		writeStoreError(w, err)

		return
	}

	writeJSON(w, http.StatusCreated, u)
}

func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if !readJSON(w, r, &req) {
		return
	}

	ctx := r.Context()
	id := r.PathValue("id")

	existing, err := s.store.GetUser(ctx, id)
	if err != nil {
		writeStoreError(w, err)

		return
	}

	req.Service = existing.Service

	if msg := req.validate(false); msg != "" {
		writeError(w, http.StatusBadRequest, msg)

		return
	}

	demoting := existing.IsAdmin() && !existing.Disabled && (req.Role != store.RoleAdmin || req.Disabled)
	if demoting {
		if id == currentUser(r).ID {
			writeError(w, http.StatusBadRequest, "you cannot remove your own admin access")

			return
		}

		n, err := s.store.CountActiveAdmins(ctx)
		if err != nil {
			writeStoreError(w, err)

			return
		}

		if n <= 1 {
			writeError(w, http.StatusBadRequest, "at least one active admin is required")

			return
		}
	}

	u := &store.User{
		ID: id, Username: req.Username, DisplayName: req.DisplayName, Email: req.Email,
		Role: req.Role, Disabled: req.Disabled, GroupIDs: req.GroupIDs, Service: req.Service,
	}

	if req.Password != "" {
		// A user linked to single sign-on has no dataport password; unlink
		// the provider first to make the account local.
		if providers, err := s.store.UserProviders(ctx, id); err != nil || len(providers) > 0 {
			if err != nil {
				writeStoreError(w, err)

				return
			}

			writeError(w, http.StatusBadRequest, "this user signs in with single sign-on; unlink it before setting a password")

			return
		}

		if u.PasswordHash, err = auth.HashPassword(req.Password); err != nil {
			writeStoreError(w, err)

			return
		}
	}

	// Omitted groups stay as they are; [] removes the user from every group.
	if u.GroupIDs == nil {
		u.GroupIDs = existing.GroupIDs
	}

	if err := s.store.UpdateUser(ctx, u); err != nil {
		writeStoreError(w, err)

		return
	}

	writeJSON(w, http.StatusOK, u)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")

	if id == currentUser(r).ID {
		writeError(w, http.StatusBadRequest, "you cannot delete yourself")

		return
	}

	u, err := s.store.GetUser(ctx, id)
	if err != nil {
		writeStoreError(w, err)

		return
	}

	if u.IsAdmin() && !u.Disabled {
		n, err := s.store.CountActiveAdmins(ctx)
		if err != nil {
			writeStoreError(w, err)

			return
		}

		if n <= 1 {
			writeError(w, http.StatusBadRequest, "at least one active admin is required")

			return
		}
	}

	// The user's own pools and transactions go with them: their personal
	// connections and their accounts on shared ones. Read before deleting,
	// as the rows go with the user.
	personal, _ := s.store.PersonalConnections(ctx, id)
	creds, _ := s.store.UserCredentials(ctx, id)

	if err := s.store.DeleteUser(ctx, id); err != nil {
		writeStoreError(w, err)

		return
	}

	for _, c := range personal {
		s.engine.Forget(c.ID)
	}

	for connID := range creds {
		s.engine.ForgetUser(connID, id)
	}

	w.WriteHeader(http.StatusNoContent)
}
