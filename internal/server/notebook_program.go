package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

const (
	// keptCalls is how many cells run by programs a run lists; older ones
	// that completed are only counted.
	keptCalls = 200
	// emailStep is the path of a sent email in a run; no cell can have it.
	emailStep = "@email"
	// askTimeout is how long a program waits for the user's confirmation.
	askTimeout = 10 * time.Minute
)

var (
	errProgramsOff = errors.New("programs in notebooks are turned off on this server")
	// errPreviewStop ends a program in a preview, at its first write.
	errPreviewStop = errors.New("the preview stops before the first write")
)

// notebookRunner is one run of a notebook.
type notebookRunner struct {
	s           *Server
	user        *store.User
	n           *store.Notebook
	doc         notebook.Document
	run         *store.NotebookRun
	p           runPolicy
	out         notebookResult
	outputBytes int
	// calls counts the listed cells of the program that runs now.
	calls int
	// active are the cells running: a program and what it runs. streams
	// counts the open queries by connection.
	active  []*notebookCellResult
	streams map[string]int
	// wiped are the transfer cells whose table a program emptied.
	wiped map[string]bool
	// stateBase is what the notebook remembered, state what programs made
	// of it; nil until one asks.
	stateBase, state map[string]any
	printed          *runOutput
}

// notebookScope is what a cell sees: the inputs, and the cells that ran
// before it. Every call of a program has a scope of its own.
type notebookScope struct {
	req            notebookRunRequest
	values         map[string]any
	partial, whole map[string]bool
	// calledBy names the program that runs the cell.
	calledBy string
	// given are the rows a program hands to a sink.
	given *[]map[string]any
}

// programHost runs what one program asks for.
type programHost struct {
	x    *notebookRunner
	ctx  context.Context
	cell notebook.Cell
	req  notebookRunRequest
	// shown is the write a preview stopped at.
	shown string
	// allowed are the cells whose further writes the user allowed at once;
	// true includes writes that change every row, as the user saw one.
	allowed map[string]bool
}

func (x *notebookRunner) program(ctx context.Context, cell notebook.Cell, sc notebookScope, username string, cr *notebookCellResult) (*engine.ExecResult, error) {
	if !x.s.notebookCfg().Programs {
		return nil, errProgramsOff
	}
	if err := needWhole(sc.partial, cell.Dependencies...); err != nil {
		return nil, err
	}
	if cell.TimeoutSec != nil && *cell.TimeoutSec > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(*cell.TimeoutSec)*time.Second)
		defer cancel()
	}
	in := notebook.ProgramInput{Data: sc.req.Data, Cells: map[string][]map[string]any{}, User: username, Now: time.UnixMilli(x.run.CreatedAt).UTC()}
	for _, p := range cell.Dependencies {
		in.Cells[p] = cellRows(sc.values, p)
	}
	in.Print = func(text string) { x.printed.add(cell.Path, text) }
	if cell.Program.UsesState() {
		var err error
		if in.State, err = x.loadState(ctx); err != nil {
			return nil, err
		}
	}
	host := &programHost{x: x, ctx: ctx, cell: cell, req: sc.req, allowed: map[string]bool{}}
	x.calls = 0
	rows, printed, err := cell.Program.Run(ctx, in, host)

	result := &engine.ExecResult{Results: []*engine.ResultSet{}}
	if err == nil {
		sc.values[cell.Path] = rows
		result = rowsResult("-- program", rows, sc.req.Skip[cell.Path])
	}
	if len(printed) > 0 {
		lines := make([][]any, len(printed))
		for i, line := range printed {
			lines[i] = []any{line}
		}
		result.Results = append(result.Results, &engine.ResultSet{Kind: "rows", Statement: "-- print", Columns: []engine.Column{{Name: "print"}}, Rows: lines})
	}
	if errors.Is(err, errPreviewStop) {
		cr.Status, cr.SQL = "preview", host.shown
		err = nil
	}
	return result, err
}

// steps lists what a call runs: the cell after those it needs. Rows given
// to a sink take the place of the cell it would take them from.
func (h *programHost) steps(target notebook.Cell, given bool) ([]notebook.Cell, error) {
	if !given {
		return h.x.doc.Plan(target.Path, true)
	}
	var out []notebook.Cell
	for _, dep := range target.Dependencies {
		plan, err := h.x.doc.Plan(dep, true)
		if err != nil {
			return nil, err
		}
		for _, c := range plan {
			if !slices.ContainsFunc(out, func(o notebook.Cell) bool { return o.Path == c.Path }) {
				out = append(out, c)
			}
		}
	}
	return append(out, target), nil
}

func (h *programHost) Call(target string, data map[string]any, rows *[]map[string]any) (notebook.CallResult, error) {
	x := h.x
	cell, ok := cellByPath(x.doc, target)
	if !ok {
		return notebook.CallResult{}, fmt.Errorf("cell %s not found", target)
	}
	if rows != nil {
		if cell.Sink == nil && cell.Transfer == nil {
			return notebook.CallResult{}, fmt.Errorf("cell %s takes no rows; only a transfer or a cell that sends to an HTTP API does", target)
		}
		// Rows of the program pass the check the sink's own rows would.
		if cell.Sink == nil {
		} else if from, ok := cellByPath(x.doc, cell.Sink.From); ok && from.Check != nil {
			if err := from.Check.Verify(len(*rows)); err != nil {
				return notebook.CallResult{Error: err.Error()}, nil
			}
		}
	}
	inputs, err := h.inputs(data)
	if err != nil {
		return notebook.CallResult{}, err
	}
	steps, err := h.steps(cell, rows != nil)
	if err != nil {
		return notebook.CallResult{}, err
	}
	sc := notebookScope{
		req:    notebookRunRequest{Data: inputs, Preview: h.req.Preview, Confirmations: map[string]string{}},
		values: map[string]any{}, partial: map[string]bool{}, whole: wholeCells(steps), calledBy: h.cell.Path,
	}
	sc.whole[target] = true
	var cr notebookCellResult
	var result *engine.ExecResult
	for i, step := range steps {
		if i == len(steps)-1 {
			sc.given = rows
		}
		if cr, result, err = h.step(step, sc); err != nil {
			break
		}
	}
	// The run itself ending, by a stop, a limit or a refusal, is not for
	// the program to handle.
	var stop *programStop
	if errors.As(err, &stop) || h.ctx.Err() != nil {
		return notebook.CallResult{}, err
	}
	if err == nil && cr.Status == "preview" {
		h.shown = "-- next: " + target + "\n" + cr.SQL
		return notebook.CallResult{}, errPreviewStop
	}
	out := notebook.CallResult{OK: err == nil, Count: cr.Rows}
	if err != nil {
		out.Error = cr.Error
	}
	switch {
	case cell.Write && result != nil:
		out.Rows, _ = lastRows(result)
		// Times differ from run to run; programs see the same every time.
		for _, row := range out.Rows {
			delete(row, "duration_ms")
		}
	case err == nil:
		if err := needWhole(sc.partial, target); err != nil {
			return notebook.CallResult{Error: err.Error()}, nil
		}
		out.Rows = cellRows(sc.values, target)
	}
	return out, nil
}

// programStop is an error that ends the program that caused it.
type programStop struct{ error }

func (e *programStop) Unwrap() error { return e.error }

// step runs one cell for the program. A write that needs a confirmation
// waits for it here, as what a program writes is not known before.
func (h *programHost) step(cell notebook.Cell, sc notebookScope) (notebookCellResult, *engine.ExecResult, error) {
	x := h.x
	for range 3 {
		cr, result, err := x.step(h.ctx, cell, sc)
		if cr.Status != "confirmation_required" {
			return cr, result, err
		}
		if err := h.confirm(cr); err != nil {
			return cr, nil, &programStop{fmt.Errorf("cell %s: %w", cell.Path, err)}
		}
		// The confirmed cell runs now and takes the place of the question.
		x.out.Cells = x.out.Cells[:len(x.out.Cells)-1]
		x.calls--
		sc.req.Confirmations = map[string]string{cell.Path: cr.Confirmation}
	}
	return notebookCellResult{}, nil, &programStop{fmt.Errorf("cell %s: what it writes changed after each confirmation", cell.Path)}
}

func (h *programHost) confirm(cr notebookCellResult) error {
	if everyRow, ok := h.allowed[cr.Path]; ok && (everyRow || !cr.everyRow) {
		return nil
	}
	if h.x.p.ask == nil {
		return errors.New("this write needs a confirmation, and nobody can be asked here")
	}
	all, err := h.x.p.ask(h.ctx, h.x.run, cr)
	if err == nil && all {
		h.allowed[cr.Path] = cr.everyRow
	}
	return err
}

var emailTypes = map[string]string{".csv": "text/csv", ".json": "application/json", ".txt": "text/plain", ".md": "text/markdown", ".xml": "application/xml"}

func (h *programHost) Email(m notebook.Email) error {
	x, s := h.x, h.x.s
	cfg, err := s.notificationConfig(h.ctx)
	if err != nil {
		return err
	}
	if cfg.Mail == "" {
		return errors.New("email is not set up; an administrator does under Server limits → Notifications")
	}
	if m.To, err = checkEmails(m.To); err != nil {
		return err
	}
	if len(m.To) == 0 {
		return errors.New("the email has no recipient")
	}
	for _, a := range m.To {
		if !emailAllowed(cfg.ProgramTo, a) {
			return fmt.Errorf("%s is not among the recipients the administrator allows for programs", a)
		}
	}
	msg := mailMessage{to: m.To, subject: mailSubject(m.Subject), text: m.Text, html: m.HTML, strict: true}
	if msg.subject == "" {
		return errors.New("the email needs a subject")
	}
	// Email services refuse a message without any text.
	if msg.text == "" && msg.html == "" {
		msg.text = msg.subject
	}
	shown, size := "-- email to "+strings.Join(m.To, ", ")+"\n"+msg.subject+"\n\n"+m.Text, len(m.Text)+len(m.HTML)
	if m.HTML != "" {
		shown += "\n-- html\n" + m.HTML
	}
	for _, f := range m.Files {
		kind := emailTypes[strings.ToLower(path.Ext(f.Name))]
		if kind == "" || len(f.Name) > 100 || strings.ContainsFunc(f.Name, func(r rune) bool { return r < ' ' || r == '/' || r == '\\' || r == '"' }) {
			return fmt.Errorf("attachment %q: use a plain name ending in .csv, .json, .txt, .md or .xml", f.Name)
		}
		size += len(f.Content)
		msg.files = append(msg.files, mailFile{name: f.Name, contentType: kind, content: []byte(f.Content)})
		shown += fmt.Sprintf("\n-- attachment %s, %d bytes", f.Name, len(f.Content))
	}
	if h.req.Preview {
		h.shown = shown
		return errPreviewStop
	}
	cr := notebookCellResult{Path: emailStep, CalledBy: h.cell.Path, Status: "completed", SQL: shown, StartedAt: time.Now().UnixMilli()}
	// Agents send nothing the user has not seen.
	if x.p.source == "mcp" {
		if err := h.confirm(cr); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(h.ctx, notifyTimeout+notifyAttempts*sendTime(size))
	defer cancel()
	err = s.sendMail(ctx, cfg, msg)
	cr.SQL = ""
	cr.DurationMS = time.Now().UnixMilli() - cr.StartedAt
	if err != nil {
		err = fmt.Errorf("the email was not sent: %w", err)
		cr.Status, cr.Error = "failed", err.Error()
	}
	slog.Info("notebook email", "run", x.run.ID, "notebook", x.n.ID, "user", x.user.ID, "recipients", len(m.To), "files", len(m.Files), "error", err)
	x.record(cr)
	return err
}

// emailAllowed matches an address against addresses and @domains.
func emailAllowed(allowed []string, address string) bool {
	address = strings.ToLower(address)
	_, domain, _ := strings.Cut(address, "@")
	return slices.ContainsFunc(allowed, func(a string) bool {
		a = strings.ToLower(a)
		return a == address || a == "@"+domain
	})
}

// record adds a finished cell to the run and saves its progress. A program
// keeps the last keptCalls cells it ran; the oldest completed one goes first.
func (x *notebookRunner) record(cr notebookCellResult) {
	x.out.Cells = append(x.out.Cells, cr)
	if cr.CalledBy != "" {
		x.calls++
	}
	if x.calls > keptCalls {
		mine := func(c notebookCellResult) bool { return c.CalledBy == cr.CalledBy }
		i := slices.IndexFunc(x.out.Cells, func(c notebookCellResult) bool { return mine(c) && c.Status == "completed" })
		if i < 0 {
			i = slices.IndexFunc(x.out.Cells, mine)
		}
		x.out.Cells = slices.Delete(x.out.Cells, i, i+1)
		x.calls--
		for _, a := range x.active {
			if a.Path == cr.CalledBy {
				a.Omitted++
			}
		}
	}
	x.progress()
}

// progress saves the finished and the running cells, without rows, SQL or
// bound values.
func (x *notebookRunner) progress() {
	now := x.out
	now.Cells = slices.Clone(x.out.Cells)
	for _, a := range x.active {
		now.Cells = append(now.Cells, notebookCellResult{
			Path: a.Path, CalledBy: a.CalledBy, Status: "running", Connection: a.Connection, StartedAt: a.StartedAt,
			Rows: a.Rows, Batches: a.Batches, Omitted: a.Omitted,
		})
	}
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if err := x.s.store.UpdateNotebookRun(ctx, x.run.ID, "running", notebookRunMetadata(now)); err != nil {
		slog.Error("save notebook progress", "error", err)
	}
}

// programAccess checks the cells the programs of a plan may run, before the
// run starts.
func (s *Server) programAccess(ctx context.Context, user *store.User, doc notebook.Document, plan []notebook.Cell, req notebookRunRequest, p runPolicy) error {
	for _, c := range plan {
		if c.Program == nil {
			continue
		}
		if !s.notebookCfg().Programs {
			return refuse(http.StatusForbidden, errProgramsOff.Error())
		}
		// Refused now rather than after the program has written something.
		if c.Program.Email && p.source == "mcp" && p.ask == nil && !req.Preview {
			return refuse(http.StatusForbidden, "program "+c.Path+" may send email, which the user confirms while it runs; run it in the foreground, with a client that can ask")
		}
		for _, target := range c.Program.Calls {
			steps, err := doc.Plan(target, true)
			if err != nil {
				return refuse(http.StatusBadRequest, "program "+c.Path+": "+err.Error())
			}
			for _, step := range steps {
				g, err := s.cellAccess(ctx, user, step, p, req.Preview)
				if err != nil {
					return err
				}
				if req.Background && asksFirst(step, g, p) {
					return refuse(http.StatusForbidden, "cell "+step.Path+" needs a confirmation while the program runs; run it in the foreground")
				}
			}
		}
	}
	return nil
}

// ////////////////////////////////////////////
// confirmations while a program runs

// runQuestion is a write a program waits to have confirmed. It is kept
// sealed in the store while the program waits, for any replica to show.
type runQuestion struct {
	Run        string `json:"run"`
	Key        string `json:"key"`
	Cell       string `json:"cell"`
	Connection string `json:"connection"`
	SQL        string `json:"sql"`
	Args       []any  `json:"args,omitempty"`
}

// askInWorkspace waits for the user who started the run to answer in the
// workspace.
func (s *Server) askInWorkspace(ctx context.Context, run *store.NotebookRun, cr notebookCellResult) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, askTimeout)
	defer cancel()
	q := runQuestion{Run: run.ID, Key: store.NewID(), Cell: cr.Path, Connection: cr.Connection, SQL: cr.SQL, Args: cr.Args}
	raw, err := json.Marshal(q)
	if err != nil {
		return false, err
	}
	sealed, err := s.cipher.Encrypt(string(raw))
	if err != nil {
		return false, err
	}
	if err := s.store.AskNotebookRun(ctx, run.ID, q.Key, sealed); err != nil {
		return false, err
	}
	defer func() {
		clear, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		_ = s.store.AskNotebookRun(clear, run.ID, "", "")
	}()
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, errors.New("the write was not confirmed in time")
		case <-ticker.C:
		}
		answer, err := s.store.NotebookRunAnswer(ctx, run.ID, q.Key)
		if err != nil {
			continue
		}
		switch answer {
		case "yes", "all":
			return answer == "all", nil
		case "no":
			return false, errors.New("the write was not confirmed; the program stopped before it")
		}
	}
}

// notebookQuestion gives the write the user's own run waits for, or null.
func (s *Server) notebookQuestion(w http.ResponseWriter, r *http.Request) {
	n := s.notebookFor(w, r, "run")
	if n == nil {
		return
	}
	sealed, err := s.store.NotebookRunQuestion(r.Context(), n.ID, currentUser(r).ID)
	if errors.Is(err, store.ErrNotFound) {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var q runQuestion
	raw, err := s.cipher.Decrypt(sealed)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &q)
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, q)
}

func (s *Server) answerNotebookQuestion(w http.ResponseWriter, r *http.Request) {
	n := s.notebookFor(w, r, "run")
	if n == nil {
		return
	}
	var req struct {
		Key   string `json:"key"`
		Allow bool   `json:"allow"`
		// All allows the later writes of the cell in this run too.
		All bool `json:"all"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	// Only who started the run answers, also not an administrator.
	run, err := s.ownNotebookRun(r.Context(), currentUser(r), n, r.PathValue("run"))
	if err == nil && run.UserID != currentUser(r).ID {
		err = store.ErrNotFound
	}
	if err != nil {
		writeStoreError(w, err)
		return
	}
	answer := "no"
	if req.Allow {
		answer = "yes"
		if req.All {
			answer = "all"
		}
	}
	ok, err := s.store.AnswerNotebookRun(r.Context(), run.ID, req.Key, answer)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusConflict, "the run no longer waits for this confirmation")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
