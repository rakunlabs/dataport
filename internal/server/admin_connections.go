package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

type connectionRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	DBType      string `json:"db_type"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Database    string `json:"database"`
	Username    string `json:"username"`
	// Password nil keeps the stored password; "" clears it.
	Password *string `json:"password"`
	// Proxy nil keeps the stored proxy; "" removes it. A proxy given with
	// the password shown masked keeps the stored password.
	Proxy      *string           `json:"proxy"`
	Options    map[string]string `json:"options"`
	Color      string            `json:"color"`
	ReadOnly   bool              `json:"read_only"`
	Production bool              `json:"production"`
	// UserCredentials makes users sign in with their own database account;
	// Username and Password then serve only the connection test.
	UserCredentials bool `json:"user_credentials"`
	// Limits are the pool settings; zero values use the server defaults.
	Limits    store.Limits   `json:"limits"`
	MaxRows   int            `json:"max_rows"`
	TimeoutMS int            `json:"timeout_ms"`
	Access    []store.Access `json:"access"`
	// Where the connection shows up; NotebookOnly allows it in notebook
	// cells alone and needs a shared account.
	HideWorkspace bool `json:"hide_workspace"`
	HideNotebooks bool `json:"hide_notebooks"`
	HideMCP       bool `json:"hide_mcp"`
	NotebookOnly  bool `json:"notebook_only"`
	// AllowClone lets users copy the connection into their own ones.
	AllowClone bool `json:"allow_clone"`
	// CloneOf names the connection a new one copies: its saved proxy, and
	// for an admin or the owner of a personal one its saved password, are
	// kept when the form leaves them unchanged.
	CloneOf string `json:"clone_of"`
}

func (req *connectionRequest) validate() string {
	req.Name = strings.TrimSpace(req.Name)
	req.Host = strings.TrimSpace(req.Host)

	c := &store.Connection{}
	req.apply(c)

	if err := engine.CheckConnection(c); err != nil {
		return err.Error()
	}

	if req.Proxy != nil && strings.TrimSpace(*req.Proxy) != "" {
		if !engine.SupportsProxy(req.DBType) {
			return req.DBType + " connections cannot use a proxy"
		}

		if _, err := engine.ParseProxy(*req.Proxy); err != nil {
			return err.Error()
		}

		if len(*req.Proxy) > 2000 {
			return "the proxy URL is too long"
		}

		// A named instance is found over UDP, which SOCKS does not carry.
		if req.DBType == "mssql" && strings.TrimSpace(req.Options["instance"]) != "" {
			return "a SQL Server named instance cannot be found through a proxy; enter its port instead of the instance name"
		}
	}

	switch {
	case req.Name == "" || len(req.Name) > 100:
		return "name must be 1-100 characters"
	case req.Port < 0 || req.Port > 65535:
		return "port is out of range"
	case req.MaxRows < 0:
		return "max rows cannot be negative"
	case req.TimeoutMS < 0 || req.TimeoutMS > int(24*time.Hour/time.Millisecond):
		return "timeout is out of range"
	case req.NotebookOnly && req.UserCredentials:
		return "a notebook-only connection needs a shared account"
	case req.NotebookOnly && req.HideNotebooks:
		return "a notebook-only connection cannot be hidden from notebooks"
	}

	return validateLimits(req.Limits)
}

// Pool limits stay in a range a single pool can hold safely; zero means the
// server default.
const (
	maxPoolOpen     = 100
	maxPoolDuration = 24 * 3600
)

func validateLimits(l store.Limits) string {
	switch {
	case l.MaxOpen < 0 || l.MaxOpen > maxPoolOpen:
		return "max open connections must be 0-100"
	case l.MaxIdle < 0 || l.MaxIdle > maxPoolOpen:
		return "max idle connections must be 0-100"
	case l.MaxLifetimeSec < 0 || l.MaxLifetimeSec > maxPoolDuration,
		l.MaxIdleTimeSec < 0 || l.MaxIdleTimeSec > maxPoolDuration:
		return "connection lifetimes must be at most 24 hours"
	}

	return ""
}

func (req *connectionRequest) apply(c *store.Connection) {
	c.Name = req.Name
	c.Description = req.Description
	c.DBType = req.DBType
	c.Host = req.Host
	c.Port = req.Port
	c.Database = strings.TrimSpace(req.Database)
	c.Username = strings.TrimSpace(req.Username)
	c.Options = req.Options
	c.Color = req.Color
	c.ReadOnly = req.ReadOnly
	c.Production = req.Production
	c.UserCredentials = req.UserCredentials
	c.Limits = req.Limits
	c.MaxRows = req.MaxRows
	c.TimeoutMS = req.TimeoutMS
	c.Access = req.Access
	c.HideWorkspace = req.HideWorkspace || req.NotebookOnly
	c.HideNotebooks = req.HideNotebooks
	c.HideMCP = req.HideMCP || req.NotebookOnly
	c.NotebookOnly = req.NotebookOnly
	// Which HTTP APIs may be called is the admin's choice alone.
	c.AllowClone = req.AllowClone && engine.KindOf(req.DBType) != engine.KindHTTP
}

// adminListConnections lists the shared connections, then the personal
// ones of users, which an admin may see and delete but not change.
func (s *Server) adminListConnections(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListConnections(r.Context())
	if err != nil {
		writeStoreError(w, err)

		return
	}

	for _, c := range list {
		s.showProxy(c)
	}

	writeJSON(w, http.StatusOK, list)
}

// sharedConnection loads a connection an admin defined; personal ones are
// not found, so an admin cannot point a user's saved password elsewhere.
func (s *Server) sharedConnection(ctx context.Context, id string) (*store.Connection, error) {
	c, err := s.store.GetConnection(ctx, id)
	if err != nil {
		return nil, err
	}

	if c.OwnerID != "" {
		return nil, store.ErrNotFound
	}

	return c, nil
}

func (s *Server) adminGetConnection(w http.ResponseWriter, r *http.Request) {
	c, err := s.sharedConnection(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)

		return
	}

	s.showProxy(c)
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) adminCreateConnection(w http.ResponseWriter, r *http.Request) {
	var req connectionRequest
	if !readJSON(w, r, &req) {
		return
	}

	if msg := req.validate(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)

		return
	}

	c := &store.Connection{}
	req.apply(c)

	if c.Access == nil {
		c.Access = []store.Access{}
	}

	if c.UserCredentials {
		c.Username = ""
	}

	if req.Password != nil && !req.UserCredentials {
		enc, err := s.cipher.Encrypt(*req.Password)
		if err != nil {
			writeStoreError(w, err)

			return
		}

		c.PasswordEnc = enc
	}

	var src *store.Connection

	if req.CloneOf != "" {
		var err error
		if src, err = s.sharedConnection(r.Context(), req.CloneOf); err != nil {
			writeStoreError(w, err)

			return
		}

		c.ProxyEnc = src.ProxyEnc
	}

	if err := s.sealProxy(c, req.Proxy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())

		return
	}

	if !engine.SupportsProxy(c.DBType) {
		c.ProxyEnc = ""
	}

	// A copy keeps the saved password only for the same server, reached the
	// same way, as an edit of the connection would.
	if src != nil && req.Password == nil && !c.UserCredentials && sameTarget(src, c) && s.sameProxyEnc(src.ProxyEnc, c.ProxyEnc) {
		c.PasswordEnc = src.PasswordEnc
	}

	if err := s.store.CreateConnection(r.Context(), c); err != nil {
		writeStoreError(w, err)

		return
	}

	c.HasPassword = c.PasswordEnc != ""
	s.showProxy(c)
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) adminUpdateConnection(w http.ResponseWriter, r *http.Request) {
	var req connectionRequest
	if !readJSON(w, r, &req) {
		return
	}

	if msg := req.validate(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)

		return
	}

	ctx := r.Context()

	c, err := s.sharedConnection(ctx, r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)

		return
	}

	wasPerUser := c.UserCredentials
	before := *c
	req.apply(c)

	// An omitted access list keeps who may use the connection; [] clears it.
	if req.Access == nil {
		c.Access = before.Access
	}

	if req.Password != nil {
		if c.PasswordEnc, err = s.cipher.Encrypt(*req.Password); err != nil {
			writeStoreError(w, err)

			return
		}
	}

	// A shared account is not kept for a per-user connection, so it cannot
	// be used by mistake.
	if c.UserCredentials {
		c.Username, c.PasswordEnc = "", ""
	}

	if err := s.sealProxy(c, req.Proxy); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())

		return
	}

	// A proxy that only works with a database type the connection left
	// goes with it.
	if !engine.SupportsProxy(c.DBType) {
		c.ProxyEnc = ""
	}

	// Stored passwords only go to the server they were saved for, by the
	// way they were saved for, as with Test: after a changed target or
	// proxy, the connection's password without a new one, the users' own
	// accounts and the documentation account's password are dropped.
	moved := !sameTarget(&before, c) || !s.sameProxyEnc(before.ProxyEnc, c.ProxyEnc)
	if moved && req.Password == nil {
		c.PasswordEnc = ""
	}

	if err := s.store.UpdateConnection(ctx, c); err != nil {
		writeStoreError(w, err)

		return
	}

	// Users' own accounts are dropped too when the connection goes back to
	// a shared account.
	if moved || wasPerUser && !c.UserCredentials {
		if err := s.store.DeleteConnectionCredentials(ctx, c.ID); err != nil {
			writeStoreError(w, err)

			return
		}
	}

	if moved {
		if err := s.store.ClearDocPassword(ctx, c.ID); err != nil {
			writeStoreError(w, err)

			return
		}
	}

	s.engine.Forget(c.ID)

	// Users share the snapshots of a shared account and keep their own on
	// a connection of their own accounts.
	if sharedDocs(c) {
		err = s.store.AdoptSharedDocs(ctx, c.ID)
	} else {
		err = s.store.KeepDocs(ctx, c.ID, store.DocSharedUser, nil)
	}

	if err != nil {
		writeStoreError(w, err)

		return
	}

	// Documentation kept for everyone was built against the old settings.
	if _, err := s.docConnection(ctx, c.ID); err == nil {
		s.docsChanged(c.ID, currentUser(r))
	}

	c.HasPassword = c.PasswordEnc != ""
	s.showProxy(c)
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) adminDeleteConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	if err := s.store.DeleteConnection(r.Context(), id); err != nil {
		writeStoreError(w, err)

		return
	}

	s.engine.Forget(id)
	w.WriteHeader(http.StatusNoContent)
}

// adminTestConnection tries the settings in the form. When the request
// carries the id of a saved connection and no password, the stored password
// is used, so an admin can test without typing it again.
func (s *Server) adminTestConnection(w http.ResponseWriter, r *http.Request) {
	s.testConnection(w, r, nil, s.sharedConnection)
}

// testConnection tries a connection form; saved finds the stored
// connection of the request's id, among those the caller may change. check,
// when set, refuses forms the caller may not save.
func (s *Server) testConnection(w http.ResponseWriter, r *http.Request, check func(*connectionRequest) string,
	saved func(context.Context, string) (*store.Connection, error),
) {
	var req struct {
		connectionRequest
		ID string `json:"id"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	msg := ""
	if check != nil {
		msg = check(&req.connectionRequest)
	}

	if msg == "" {
		msg = req.validate()
	}

	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)

		return
	}

	c := &store.Connection{}
	req.apply(c)

	proxy, err := s.testProxy(r.Context(), &req.connectionRequest, req.ID, saved)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())

		return
	}

	c.ProxyURL = proxy

	password := ""

	switch {
	case req.Password != nil:
		password = *req.Password
	case req.ID != "" && !req.UserCredentials:
		stored, err := saved(r.Context(), req.ID)
		if err != nil {
			writeStoreError(w, err)

			return
		}

		// The stored password only goes to the server it was saved for, by
		// the way it was saved for: a new proxy sees the connection too.
		if !sameTarget(stored, c) {
			writeError(w, http.StatusBadRequest, "enter the password to test a changed type, host, port or username")

			return
		}

		if !s.sameProxy(stored, proxy) {
			writeError(w, http.StatusBadRequest, "enter the password to test through a changed proxy")

			return
		}

		if password, err = s.cipher.Decrypt(stored.PasswordEnc); err != nil {
			writeError(w, http.StatusInternalServerError, "stored password cannot be read")

			return
		}
	}

	start := time.Now()

	if err := s.engine.Test(r.Context(), c, password); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duration_ms": time.Since(start).Milliseconds()})
}

func sameTarget(a, b *store.Connection) bool {
	return a.DBType == b.DBType && strings.EqualFold(strings.TrimSpace(a.Host), strings.TrimSpace(b.Host)) &&
		a.Port == b.Port && a.Username == b.Username && a.Options["dsn"] == b.Options["dsn"] &&
		a.Options["descriptor"] == b.Options["descriptor"] && a.Options["params"] == b.Options["params"]
}

// proxyMask stands for the stored proxy password in the form, as the
// password field leaves the stored password unshown.
const proxyMask = "xxxxx"

// sealProxy writes the requested proxy into c.ProxyEnc. nil keeps the
// stored one; "" removes it. A URL whose password is the mask keeps the
// stored password, when it is the same proxy and account.
func (s *Server) sealProxy(c *store.Connection, req *string) error {
	if req == nil {
		return nil
	}

	raw := strings.TrimSpace(*req)
	if raw == "" {
		c.ProxyEnc = ""

		return nil
	}

	u, err := engine.ParseProxy(raw)
	if err != nil {
		return err
	}

	if pw, ok := u.User.Password(); ok && pw == proxyMask {
		stored := ""
		if c.ProxyEnc != "" {
			if stored, err = s.cipher.Decrypt(c.ProxyEnc); err != nil {
				return errors.New("the saved proxy cannot be read; enter its password again")
			}
		}

		old, err := engine.ParseProxy(stored)
		if err != nil || old.Host != u.Host || old.User.Username() != u.User.Username() {
			return errors.New("enter the proxy password again for a changed proxy host or user")
		}

		u.User = old.User
		raw = u.String()
	}

	c.ProxyEnc, err = s.cipher.Encrypt(raw)

	return err
}

// showProxy fills c.Proxy, the stored proxy with its password masked.
func (s *Server) showProxy(c *store.Connection) {
	c.Proxy = ""
	if c.ProxyEnc == "" {
		return
	}

	raw, err := s.cipher.Decrypt(c.ProxyEnc)
	if err != nil {
		// Shown so the admin sees there is one to enter again.
		c.Proxy = "socks5://(unreadable)"

		return
	}

	u, err := url.Parse(raw)
	if err != nil {
		return
	}

	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			u.User = url.UserPassword(u.User.Username(), proxyMask)
		}
	}

	c.Proxy = u.String()
}

// testProxy is the proxy a connection test goes through: the form's, with
// a masked password filled in from the saved connection, or the saved one
// when the form leaves it unchanged.
func (s *Server) testProxy(ctx context.Context, req *connectionRequest, id string,
	saved func(context.Context, string) (*store.Connection, error),
) (string, error) {
	stored := &store.Connection{}

	if id != "" && (req.Proxy == nil || strings.Contains(*req.Proxy, ":"+proxyMask+"@")) {
		c, err := saved(ctx, id)
		if err != nil {
			return "", err
		}

		stored = c
	}

	if err := s.sealProxy(stored, req.Proxy); err != nil {
		return "", err
	}

	if stored.ProxyEnc == "" || !engine.SupportsProxy(req.DBType) {
		return "", nil
	}

	raw, err := s.cipher.Decrypt(stored.ProxyEnc)
	if err != nil {
		return "", errors.New("the saved proxy cannot be read; enter it again")
	}

	return raw, nil
}

// sameProxy tells whether the proxy a test goes through is the one the
// connection was saved with; an unreadable saved proxy is not.
func (s *Server) sameProxy(stored *store.Connection, proxy string) bool {
	if stored.ProxyEnc == "" {
		return proxy == ""
	}

	saved, err := s.cipher.Decrypt(stored.ProxyEnc)

	return err == nil && saved == proxy
}

// sameProxyEnc reports two sealed proxies that open to the same URL; each
// sealing differs, so the ciphertexts alone cannot tell.
func (s *Server) sameProxyEnc(a, b string) bool {
	if a == b {
		return true
	}

	if a == "" || b == "" {
		return false
	}

	pa, errA := s.cipher.Decrypt(a)
	pb, errB := s.cipher.Decrypt(b)

	return errA == nil && errB == nil && pa == pb
}
