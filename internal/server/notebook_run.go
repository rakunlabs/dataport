package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

// Run history keeps a run alive while its worker heartbeats, and deletes
// finished runs after the retention window.
const (
	notebookRunStaleAfter = 2 * time.Minute
	notebookRunRetention  = 14 * 24 * time.Hour
)

func (s *Server) expireNotebookRuns(ctx context.Context) error {
	now := time.Now()
	return s.store.MaintainNotebookRuns(ctx, now.Add(-notebookRunStaleAfter).UnixMilli(), now.Add(-notebookRunRetention).UnixMilli())
}

// ownNotebookRun returns a run of the notebook started by the user; admins
// may reach every run. Other runs are not found.
func (s *Server) ownNotebookRun(ctx context.Context, user *store.User, n *store.Notebook, id string) (*store.NotebookRun, error) {
	run, err := s.store.GetNotebookRun(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if run.NotebookID != n.ID || run.UserID != user.ID && !user.IsAdmin() {
		return nil, store.ErrNotFound
	}
	return run, nil
}

// seesAllRuns reports whether the user sees everyone's notebook runs, not
// only their own: admins, and everyone while notebooks are shared work.
// Runs keep status, timings and cell names only, never SQL, input values
// or rows.
func (s *Server) seesAllRuns(ctx context.Context, user *store.User) bool {
	return user.IsAdmin() || s.notebooksShared(ctx)
}

// allNotebookRuns lists notebook runs across notebooks, as saz's process
// list did: what runs now, who started it, from where and how long it took.
func (s *Server) allNotebookRuns(w http.ResponseWriter, r *http.Request) {
	if err := s.expireNotebookRuns(r.Context()); err != nil {
		slog.Warn("expire notebook runs", "error", err)
	}
	user := currentUser(r)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	from, _ := strconv.ParseInt(q.Get("from"), 10, 64)
	to, _ := strconv.ParseInt(q.Get("to"), 10, 64)
	f := store.NotebookRunFilter{
		NotebookID: q.Get("notebook"), Status: q.Get("status"), Source: q.Get("source"),
		Search: strings.TrimSpace(q.Get("q")), Username: strings.TrimSpace(q.Get("user")),
		From: from, To: to,
		Limit: min(200, limit), Offset: max(0, offset),
	}
	if len(f.Search) > 200 || len(f.Username) > 200 {
		writeError(w, http.StatusBadRequest, "search is too long")
		return
	}
	if q.Get("mine") != "" || !s.seesAllRuns(r.Context(), user) {
		f.UserID = user.ID
	}
	// One more than asked tells whether another page follows, also when
	// runs of notebooks the user cannot open are left out below.
	pageSize := f.Limit
	f.Limit++
	list, err := s.store.ListAllNotebookRuns(r.Context(), f)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	more := len(list) > pageSize
	list = list[:min(len(list), pageSize)]
	// A run of a notebook the user may no longer open is left out.
	out := make([]*store.NotebookRun, 0, len(list))
	for _, run := range list {
		if run.UserID != user.ID && !user.IsAdmin() {
			if _, err := s.store.GetNotebook(r.Context(), user, run.NotebookID, false); err != nil {
				continue
			}
		}
		out = append(out, run)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": out, "more": more})
}

type notebookRunRequest struct {
	Version    int            `json:"version"`
	Cell       string         `json:"cell"`
	Data       map[string]any `json:"data"`
	Preview    bool           `json:"preview"`
	Background bool           `json:"background"`
	// A confirmation binds the exact SQL, bound values and connection.
	Confirmations map[string]string `json:"confirmations"`
	// AllowWrites is the user's consent, given before the run, to all of its
	// writes, also those that change every row. Only the workspace can give it.
	AllowWrites bool `json:"allow_writes"`
	// Skip leaves out the first rows of a cell's results, for paging
	// through them from MCP; by cell path.
	Skip map[string]int `json:"-"`
}

type notebookCellResult struct {
	Path         string             `json:"path"`
	Status       string             `json:"status"`
	Error        string             `json:"error,omitempty"`
	DurationMS   int64              `json:"duration_ms"`
	Result       *engine.ExecResult `json:"result,omitempty"`
	SQL          string             `json:"sql,omitempty"`
	Args         []any              `json:"args,omitempty"`
	Confirmation string             `json:"confirmation,omitempty"`
	// NeedsConfirmation marks a write cell that runs only with its
	// Confirmation: on a production connection, or with an UPDATE or
	// DELETE without WHERE.
	NeedsConfirmation bool `json:"needs_confirmation,omitempty"`
	// everyRow marks a write that changes every row of a table.
	everyRow bool
	// Connection names the connection the cell ran on, StartedAt when it
	// started (Unix ms) and Rows the rows it read or changed.
	Connection string `json:"connection,omitempty"`
	StartedAt  int64  `json:"started_at,omitempty"`
	Rows       int64  `json:"rows,omitempty"`
	// HTTP counts the requests of an HTTP cell.
	HTTP *httpSummary `json:"http,omitempty"`
	// CalledBy names the program that ran the cell.
	CalledBy string `json:"called_by,omitempty"`
	// Batches counts the parts a program read the cell in, and Omitted the
	// earlier cells a program ran that the run leaves out.
	Batches int `json:"batches,omitempty"`
	Omitted int `json:"omitted,omitempty"`
}

type notebookResult struct {
	ID         string               `json:"id"`
	Status     string               `json:"status"`
	Error      string               `json:"error,omitempty"`
	Cells      []notebookCellResult `json:"cells"`
	DurationMS int64                `json:"duration_ms"`
}

func confirmationDigest(connection, sql string, args []any) string {
	b, _ := json.Marshal([]any{connection, sql, args})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *Server) runNotebook(w http.ResponseWriter, r *http.Request) {
	n := s.notebookFor(w, r, "run")
	if n == nil {
		return
	}
	var req notebookRunRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Version != n.Version {
		writeError(w, http.StatusConflict, "notebook changed; reload before running")
		return
	}
	s.startNotebookRun(w, r, n, n.Document, n.Version, req, nil)
}

// methodQuery is the HTTP QUERY method: a request with a body that, like
// GET, must not change anything.
const methodQuery = "QUERY"

// Published endpoints accept bearer tokens only, not ambient browser cookies.
// GET and QUERY are always read-only; POST preserves token and grant
// restrictions. Writes to production need an admin's permission on the
// connection (there is no interactive confirmation here). GET takes the input as query parameters, POST and
// QUERY as a JSON object in the body.
func (s *Server) publishedNotebook(w http.ResponseWriter, r *http.Request) {
	caller, status, msg := s.mcpAuthenticate(r)
	if caller == nil {
		writeError(w, status, msg)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, caller.user))
	if !s.notebooksAllowed(r.Context(), caller.user) {
		writeError(w, http.StatusForbidden, errNotebooksOff.Error())
		return
	}
	n, err := s.store.GetNotebook(r.Context(), caller.user, r.PathValue("path"), true)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeStoreError(w, err)
		return
	}
	if err != nil || n.Published == nil {
		writeError(w, http.StatusNotFound, "published notebook not found")
		return
	}
	if n.Permission == "view" {
		writeError(w, http.StatusForbidden, "notebook permission denied")
		return
	}
	data := map[string]any{}
	if r.Method == http.MethodPost || r.Method == methodQuery {
		if !readJSON(w, r, &data) {
			return
		}
	} else {
		for k, values := range r.URL.Query() {
			if len(values) != 1 {
				writeError(w, http.StatusBadRequest, "duplicate query parameter")
				return
			}
			var p *notebook.Parameter
			for i := range n.Published.Parameters {
				if n.Published.Parameters[i].Name == k {
					p = &n.Published.Parameters[i]
					break
				}
			}
			var v any = values[0]
			if p != nil && p.Type != "string" {
				if err := json.Unmarshal([]byte(values[0]), &v); err != nil {
					writeError(w, http.StatusBadRequest, "invalid query parameter "+k)
					return
				}
			}
			data[k] = v
		}
	}
	s.startNotebookRun(w, r, n, *n.Published, n.PublishedVersion, notebookRunRequest{Cell: r.PathValue("cell"), Data: data}, caller)
}

func (s *Server) startNotebookRun(w http.ResponseWriter, r *http.Request, n *store.Notebook, doc notebook.Document, version int, req notebookRunRequest, caller *mcpCaller) {
	policy := runPolicy{source: "notebook", allowWrites: req.AllowWrites, allowEveryRow: req.AllowWrites}
	if !req.Background {
		policy.ask = s.askInWorkspace
	}
	if caller != nil {
		// Published endpoints cannot ask anyone to confirm a production
		// write, and GET never changes data.
		policy = runPolicy{caller: caller, readOnly: caller.token.ReadOnly || r.Method == http.MethodGet || r.Method == methodQuery, noProductionWrites: true, source: "endpoint"}
	}

	out, run, err := s.beginNotebookRun(r.Context(), currentUser(r), n, doc, version, req, policy)
	if err != nil {
		writeNotebookError(w, err)
		return
	}

	if out == nil {
		writeJSON(w, http.StatusAccepted, run)

		return
	}

	status := http.StatusOK
	if out.Status == "failed" {
		status = http.StatusUnprocessableEntity
	}
	if out.Status == "confirmation_required" {
		status = http.StatusConflict
	}
	writeJSON(w, status, out)
}

// runPolicy says who asks for a run and what they may do with it.
type runPolicy struct {
	// caller is set for bearer-token callers (published endpoints and MCP):
	// its connection scope applies and the token is rechecked between cells.
	caller *mcpCaller
	// readOnly refuses plans with write or transfer cells.
	readOnly bool
	// noProductionWrites refuses writes on production connections, for
	// callers that cannot show the user the SQL to confirm.
	noProductionWrites bool
	source             string
	// scheduled lets a run write to the production connections whose admin
	// allows schedules to, without anyone confirming.
	scheduled bool
	// allowWrites runs production writes without asking, as the user allowed
	// them all before the run.
	allowWrites bool
	// allowEveryRow does the same for writes that change every row of a
	// table; a schedule may have it.
	allowEveryRow bool
	// done is told the outcome of a run that started.
	done func(notebookResult)
	// ask has the user confirm a write while a program runs; nil refuses it.
	// all allows the later writes of the same cell too.
	ask func(context.Context, *store.NotebookRun, notebookCellResult) (all bool, err error)
}

// runFailure is a refusal before anything ran, with its HTTP status.
type runFailure struct {
	status int
	msg    string
}

func (e *runFailure) Error() string { return e.msg }

// takeNotebookSlot counts a run in, unless max runs are going already.
func (s *Server) takeNotebookSlot(max int) bool {
	s.notebookMu.Lock()
	defer s.notebookMu.Unlock()
	if s.notebookRunning >= max {
		return false
	}
	s.notebookRunning++
	return true
}

func (s *Server) releaseNotebookSlot() {
	s.notebookMu.Lock()
	s.notebookRunning--
	s.notebookMu.Unlock()
}

func refuse(status int, msg string) error { return &runFailure{status: status, msg: msg} }

// beginNotebookRun checks a plan against the caller's access and runs it. A
// foreground run returns its result; a background run returns the run
// record at once and keeps going after ctx ends.
func (s *Server) beginNotebookRun(ctx context.Context, user *store.User, n *store.Notebook, doc notebook.Document, version int, req notebookRunRequest, p runPolicy) (*notebookResult, *store.NotebookRun, error) {
	data, err := doc.Inputs(req.Data)
	if err != nil {
		return nil, nil, refuse(http.StatusBadRequest, err.Error())
	}
	req.Data = data
	plan, err := doc.Plan(req.Cell, true)
	if err != nil {
		return nil, nil, refuse(http.StatusBadRequest, err.Error())
	}
	if len(plan) == 0 {
		return nil, nil, refuse(http.StatusBadRequest, "no enabled cells")
	}
	// Resolve the entire plan before the first SQL statement. Repeat before
	// every cell too, so background work does not retain revoked access.
	for _, c := range plan {
		if _, err := s.cellAccess(ctx, user, c, p, req.Preview); err != nil {
			return nil, nil, err
		}
	}
	if err := s.programAccess(ctx, user, doc, plan, req, p); err != nil {
		return nil, nil, err
	}
	if req.Preview && req.Background {
		return nil, nil, refuse(http.StatusBadRequest, "preview cannot run in background")
	}
	limits := s.notebookCfg()
	if !s.takeNotebookSlot(limits.MaxConcurrent) {
		return nil, nil, refuse(http.StatusTooManyRequests, "too many notebook runs; try again later")
	}
	run := &store.NotebookRun{NotebookID: n.ID, UserID: user.ID, Version: version, Source: p.source}
	if err := s.store.CreateNotebookRun(ctx, run); err != nil {
		s.releaseNotebookSlot()
		return nil, nil, err
	}
	if req.Background {
		ctx = context.WithoutCancel(ctx)
	}
	// Bound whole-notebook resource use even where query timeouts are
	// disabled, unless an administrator lifted the limit.
	var cancel context.CancelFunc
	if limits.MaxDuration > 0 {
		ctx, cancel = context.WithTimeout(ctx, limits.MaxDuration)
	} else {
		ctx, cancel = context.WithCancel(ctx)
	}
	if !s.addWorker() {
		cancel()
		s.releaseNotebookSlot()
		_ = s.store.UpdateNotebookRun(context.WithoutCancel(ctx), run.ID, "cancelled", map[string]string{"error": "the server is shutting down"})
		return nil, nil, refuse(http.StatusServiceUnavailable, "the server is shutting down")
	}
	stopShutdown := context.AfterFunc(s.notebookContext, cancel)
	work := func() notebookResult {
		defer s.notebookWorkers.Done()
		defer s.releaseNotebookSlot()
		defer stopShutdown()
		defer cancel()
		out := s.executeNotebook(ctx, user, n, doc, plan, req, run, p)
		if p.done != nil {
			p.done(out)
		}
		return out
	}
	if req.Background {
		go work()
		return nil, run, nil
	}
	out := work()
	return &out, run, nil
}

// cellGrants are the connections one cell runs on.
type cellGrants struct {
	// src is nil for a cell that only uses the rows of other cells.
	src         *store.Grant
	srcPassword string
	// dst and dstPassword are set for transfer and HTTP sink cells.
	dst         *store.Grant
	dstPassword string
}

// needsConfirmation reports whether a cell writes to a production database
// and so runs only with the user's confirmation of the exact SQL. Transfers
// only read their source, so their target counts.
func needsConfirmation(c notebook.Cell, g cellGrants) bool {
	if c.Sink != nil || c.Transfer != nil {
		return g.dst.Connection.Production
	}
	return c.Write && g.src != nil && g.src.Connection.Production
}

// changesEveryRow reports a write cell that may have an UPDATE or DELETE
// without WHERE; it runs only with the user's confirmation of the exact SQL,
// on any connection. A template's SQL is known only once rendered, so a
// templated write cell asks before the run like this too, and the rendered
// SQL is checked again when it runs.
func changesEveryRow(c notebook.Cell, g cellGrants) bool {
	// A transfer that wipes its target deletes every row there.
	if c.Transfer != nil {
		return c.Transfer.Wipe
	}

	if !c.Write || c.Sink != nil || c.Program != nil {
		return false
	}

	if c.Template {
		return mayChangeEveryRow(c.SQL)
	}

	d, err := engine.DriverFor(g.src.Connection)

	return err == nil && len(engine.Unbounded(d, c.SQL)) > 0
}

// mayChangeEveryRow is a cheap look at a template: it may hold an UPDATE or
// DELETE whose WHERE depends on how it renders.
func mayChangeEveryRow(sql string) bool {
	upper := strings.ToUpper(sql)

	return strings.Contains(upper, "UPDATE") || strings.Contains(upper, "DELETE")
}

// unattendedMayWrite reports a run nobody can confirm, by a schedule or a
// published endpoint, that writes to a connection whose admin allows it.
func unattendedMayWrite(c notebook.Cell, g cellGrants, p runPolicy) bool {
	option := "allow_scheduled"
	if !p.scheduled {
		if p.source != "endpoint" {
			return false
		}
		option = "allow_endpoints"
	}
	target := writeTarget(c, g)
	return target != nil && target.Connection.Options[option] == "true"
}

// writeTarget is the connection a writing cell writes to.
func writeTarget(c notebook.Cell, g cellGrants) *store.Grant {
	if c.Sink != nil || c.Transfer != nil {
		return g.dst
	}
	return g.src
}

// mayEveryRow reports a run that may change every row of a table unasked.
// Schedules have a permission of their own for it; for endpoints it comes
// with that of the connection.
func mayEveryRow(c notebook.Cell, g cellGrants, p runPolicy) bool {
	return p.allowEveryRow || p.source == "endpoint" && unattendedMayWrite(c, g, p)
}

// asksFirst reports a production write that this run may not do unasked.
func asksFirst(c notebook.Cell, g cellGrants, p runPolicy) bool {
	return needsConfirmation(c, g) && !p.allowWrites && !unattendedMayWrite(c, g, p)
}

// cellAccess checks one cell against the user's grants and the run policy,
// before a run and again before the cell runs. A preview renders write
// cells without running them, so it needs neither write access nor a
// production confirmation.
func (s *Server) cellAccess(ctx context.Context, user *store.User, c notebook.Cell, p runPolicy, preview bool) (cellGrants, error) {
	var g cellGrants
	var err error
	if p.caller != nil && p.caller.scope != "" && slices.ContainsFunc(c.Connections(), func(id string) bool { return id != p.caller.scope }) {
		return g, refuse(http.StatusForbidden, "notebook uses a connection outside this token's scope")
	}
	if c.ConnectionID != "" {
		if g.src, g.srcPassword, err = s.resolveNotebookGrant(ctx, user, c.ConnectionID); err != nil {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+": connection unavailable or database sign-in required")
		}
		if g.src.Connection.HideNotebooks {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+": connection is not available in notebooks")
		}
		if c.Write && c.Transfer == nil && c.Sink == nil && g.src.ReadOnly {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+": connection is read-only")
		}
	}
	if c.Sink != nil {
		// A preview sends nothing, so it needs no write access.
		g.dst, g.dstPassword, err = s.resolveNotebookGrant(ctx, user, c.Sink.ConnectionID)
		if err != nil || g.dst.Connection.HideNotebooks || g.dst.ReadOnly && !preview {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+": HTTP target unavailable or read-only")
		}
	}
	if c.Transfer != nil {
		g.dst, g.dstPassword, err = s.resolveNotebookGrant(ctx, user, c.Transfer.ConnectionID)
		if err != nil || g.dst.ReadOnly || g.dst.Connection.HideNotebooks {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+": transfer target unavailable or read-only")
		}
	}
	if c.Write && p.readOnly && !preview {
		return g, refuse(http.StatusForbidden, "cell "+c.Path+" writes, and this run may only read")
	}
	if p.noProductionWrites && asksFirst(c, g, p) && !preview {
		if p.scheduled {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+" writes to a production connection, where an administrator has not allowed schedules to write")
		}
		if p.source == "endpoint" {
			return g, refuse(http.StatusForbidden, "cell "+c.Path+" writes to a production connection, where an administrator has not allowed published endpoints to write")
		}
		return g, refuse(http.StatusForbidden, "cell "+c.Path+" writes to a production database, which needs a confirmation this caller cannot give")
	}
	// A template is checked once rendered, when the cell runs; it stops
	// there unconfirmed.
	if p.noProductionWrites && !mayEveryRow(c, g, p) && !c.Template && changesEveryRow(c, g) && !preview {
		return g, refuse(http.StatusForbidden, "cell "+c.Path+" has an UPDATE or DELETE without WHERE, which needs a confirmation this caller cannot give")
	}
	// The user's agent policy holds for every bearer token, on published
	// endpoints as on MCP.
	if p.caller != nil {
		if g.src != nil {
			if err := s.mcpCellAccess(ctx, p.caller, c, g.src, false); err != nil {
				return g, err
			}
		}
		if c.Sink != nil {
			if err := s.mcpCellAccess(ctx, p.caller, c, g.dst, !preview); err != nil {
				return g, err
			}
		}
		if c.Transfer != nil {
			if err := s.mcpCellAccess(ctx, p.caller, c, g.dst, true); err != nil {
				return g, err
			}
		}
	}
	return g, nil
}

// mcpCellAccess applies the user's MCP policy to a cell an agent runs. Every
// connection a cell touches must be open to agents; a writing cell needs a
// mode that allows its statements, and a transfer target needs write.
func (s *Server) mcpCellAccess(ctx context.Context, caller *mcpCaller, c notebook.Cell, g *store.Grant, target bool) error {
	if g.Connection.HideMCP {
		return refuse(http.StatusForbidden, "cell "+c.Path+": connection "+g.Connection.Name+" is not available to agents")
	}
	mode, err := s.mcpMode(ctx, caller, g)
	if err != nil {
		return err
	}
	switch {
	case mode == store.MCPOff:
		err = mcpAllows(mode, g, "")
	case target && !mode.AtLeast(store.MCPWrite):
		err = mcpAllows(store.MCPRead, g, "")
	case !target && c.Write && c.Transfer == nil && c.Sink == nil:
		err = mcpAllows(mode, g, c.SQL)
	}
	if err != nil {
		return refuse(http.StatusForbidden, "cell "+c.Path+": "+err.Error())
	}
	return nil
}

func (s *Server) notebookRuns(w http.ResponseWriter, r *http.Request) {
	n := s.notebookFor(w, r, "view")
	if n == nil {
		return
	}
	// Expire abandoned jobs on reads as well as on server maintenance.
	if err := s.expireNotebookRuns(r.Context()); err != nil {
		slog.Warn("expire notebook runs", "error", err)
	}
	userID := currentUser(r).ID
	if s.seesAllRuns(r.Context(), currentUser(r)) {
		userID = ""
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit = min(100, max(1, limit))
	if r.URL.Query().Get("limit") == "" {
		limit = 25
	}
	list, err := s.store.ListAllNotebookRuns(r.Context(), store.NotebookRunFilter{NotebookID: n.ID, UserID: userID, Limit: limit, Offset: max(0, offset)})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// notebookRunAction shows a run to whoever may view the notebook's runs,
// and cancels it for whoever may run the notebook; either way only the
// user's own runs, or every run for an admin.
func (s *Server) notebookRunAction(w http.ResponseWriter, r *http.Request) {
	permission := "view"
	if r.Method == http.MethodPost {
		permission = "run"
	}
	n := s.notebookFor(w, r, permission)
	if n == nil {
		return
	}
	run, err := s.ownNotebookRun(r.Context(), currentUser(r), n, r.PathValue("run"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if r.Method == http.MethodPost {
		if err := s.store.CancelNotebookRun(r.Context(), run.ID); err != nil {
			writeStoreError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*store.NotebookRun
		Errors []runError `json:"errors,omitempty"`
		Output []runPrint `json:"output,omitempty"`
	}{run, s.runErrors(r.Context(), run.ID), s.runOutput(r.Context(), run.ID)})
}

func (s *Server) maintainNotebookRuns(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if err := s.expireNotebookRuns(ctx); err != nil && ctx.Err() == nil {
			slog.Error("notebook maintenance", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
