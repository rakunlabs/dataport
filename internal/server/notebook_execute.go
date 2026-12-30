package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func notebookPublicError(user *store.User, err error) string {
	var ce *engine.ConnError
	if errors.As(err, &ce) && !user.IsAdmin() {
		return "cannot reach the database, contact your administrator"
	}
	if errors.Is(err, errSecret) {
		return "connection secret cannot be read"
	}
	return err.Error()
}

func (s *Server) executeNotebook(ctx context.Context, user *store.User, n *store.Notebook, doc notebook.Document, plan []notebook.Cell, req notebookRunRequest, run *store.NotebookRun, p runPolicy) notebookResult {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	printed := &runOutput{}
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				check, done := context.WithTimeout(context.Background(), 5*time.Second)
				s.keepRunOutput(check, run.ID, printed)
				ok, err := s.store.HeartbeatNotebookRun(check, run.ID)
				done()
				// A store error may be transient; a stale run is expired by
				// maintenance and then fences this worker out.
				if err != nil {
					slog.Warn("notebook heartbeat", "run", run.ID, "error", err)
					continue
				}
				if !ok {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { close(stop); <-stopped }()
	start := time.Now()
	x := &notebookRunner{printed: printed, wiped: map[string]bool{}, s: s, user: user, n: n, doc: doc, run: run, p: p, streams: map[string]int{}, out: notebookResult{ID: run.ID, Status: "completed", Cells: []notebookCellResult{}}}
	// Cells whose rows are sent, compared, counted or read by a program are
	// read whole.
	sc := notebookScope{req: req, values: map[string]any{}, partial: map[string]bool{}, whole: wholeCells(plan)}
	for _, cell := range plan {
		if _, _, err := x.step(ctx, cell, sc); err != nil {
			break
		}
	}
	finish, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	// What programs remember counts once the whole run completed.
	if x.out.Status == "completed" && !req.Preview {
		if err := x.saveState(finish); err != nil {
			x.out.Status, x.out.Error = "failed", err.Error()
		}
	}
	out := x.out
	out.DurationMS = time.Since(start).Milliseconds()
	if req.Preview && out.Status == "completed" {
		out.Status = "preview"
	}
	s.keepRunErrors(finish, out)
	s.keepRunOutput(finish, run.ID, printed)
	if err := s.store.UpdateNotebookRun(finish, run.ID, out.Status, notebookRunMetadata(out)); err != nil {
		slog.Error("finish notebook run", "error", err)
	}
	return out
}

// step runs one cell and records it in the run. The error of a cell a
// program called is for the program; any other ends the run.
func (x *notebookRunner) step(ctx context.Context, cell notebook.Cell, sc notebookScope) (notebookCellResult, *engine.ExecResult, error) {
	s, user, run, p := x.s, x.user, x.run, x.p
	req, values, partial, whole := sc.req, sc.values, sc.partial, sc.whole
	cr := notebookCellResult{Path: cell.Path, Status: "completed", CalledBy: sc.calledBy}
	cellStart := time.Now()
	var result *engine.ExecResult
	err := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		fresh, access, err := x.access(ctx, cell, req.Preview)
		if err != nil {
			return err
		}
		g, password := access.src, access.srcPassword
		switch {
		case access.dst != nil && (cell.Sink != nil || g == nil):
			cr.Connection = access.dst.Connection.Name
		case g != nil:
			cr.Connection = g.Connection.Name
		}
		// The run history shows the cell running, on which connection
		// and since when, before it finishes.
		cr.StartedAt = time.Now().UnixMilli()
		x.begin(&cr)
		vars := notebook.HTTPVars{Data: req.Data, Cells: values, User: fresh.Username}
		switch {
		case cell.Compare != nil:
			left, right := cell.Compare.Left, cell.Compare.Right
			if err := needWhole(partial, left, right); err != nil {
				return err
			}
			rows, err := cell.Compare.Rows(cellRows(values, left), cellRows(values, right))
			if err != nil {
				return err
			}
			values[cell.Path] = rows
			result = rowsResult("-- rows of "+left+" missing in "+right, rows, req.Skip[cell.Path])
			return nil
		case cell.Program != nil:
			result, err = x.program(ctx, cell, sc, fresh.Username, &cr)
			return err
		case cell.Check != nil:
			from := cell.Check.From
			if err := needWhole(partial, from); err != nil {
				return err
			}
			rows := cellRows(values, from)
			if err := cell.Check.Verify(len(rows)); err != nil {
				return err
			}
			values[cell.Path] = rows
			result = rowsResult("-- rows of "+from, []map[string]any{{"rows": len(rows)}}, 0)
			return nil
		case cell.Request != nil:
			rows, err := s.readHTTP(ctx, fresh, cell, access, vars, run.Source, &cr)
			if err != nil {
				return err
			}
			values[cell.Path] = rows
			result = rowsResult("-- GET "+cell.Request.Path, rows, req.Skip[cell.Path])
			return nil
		case cell.Transfer != nil && sc.given != nil:
			result, err = x.transfer(ctx, fresh, cell, access, transferSource{rows: *sc.given}, req, &cr)
			return err
		case cell.Transfer != nil && cell.Transfer.Given:
			return errors.New("this cell writes the rows a program gives it; run the program instead")
		case cell.Sink != nil && sc.given != nil:
			result, err = s.sendHTTP(ctx, fresh, cell, access, *sc.given, vars, req, p, run.Source, &cr)
			return err
		case cell.Sink != nil && cell.Sink.Given:
			return errors.New("this cell sends the rows a program gives it; run the program instead")
		case cell.Sink != nil && cell.Sink.From != "":
			if err := needWhole(partial, cell.Sink.From); err != nil {
				return err
			}
			result, err = s.sendHTTP(ctx, fresh, cell, access, cellRows(values, cell.Sink.From), vars, req, p, run.Source, &cr)
			return err
		}
		d, err := engine.DriverFor(g.Connection)
		if err != nil {
			return err
		}
		sql := cell.SQL
		var args []any
		if cell.Template {
			sql, args, err = notebook.RenderContext(ctx, sql, req.Data, values, func(i int) string { return engine.Placeholder(d, i) })
			if err != nil {
				return err
			}
		}
		if _, err := engine.Validate(d, sql, !cell.Write || cell.Transfer != nil || cell.Sink != nil || g.ReadOnly); err != nil {
			return err
		}
		// A template is classified as written, before rendering; what it
		// renders to must fit the caller's agent policy too.
		if cell.Template && cell.Write && cell.Transfer == nil && cell.Sink == nil && p.caller != nil {
			mode, err := s.mcpMode(ctx, p.caller, g)
			if err != nil {
				return err
			}
			if err := mcpAllows(mode, g, sql); err != nil {
				return refuse(http.StatusForbidden, "cell "+cell.Path+": "+err.Error())
			}
		}
		if cell.Transfer != nil {
			result, err = x.transfer(ctx, fresh, cell, access, transferSource{sql: sql, args: args}, req, &cr)
			return err
		}
		if cell.Sink != nil {
			read, err := s.execute(ctx, fresh, g, password, execInput{SQL: sql, Args: args, QueryID: run.ID + ":" + cell.ID, ReadOnly: true, Rows: -1, TimeoutSec: cell.TimeoutSec, Source: run.Source})
			if err != nil {
				return err
			}
			if msg := read.FirstError(); msg != "" {
				return errors.New(msg)
			}
			rows, truncated := lastRows(read)
			if truncated {
				return errors.New("the query returns more rows than the server's row limit; nothing was sent")
			}
			result, err = s.sendHTTP(ctx, fresh, cell, access, rows, vars, req, p, run.Source, &cr)
			return err
		}
		if cell.Write {
			cr.Confirmation = confirmationDigest(cell.ConnectionID, sql, args)
			// UPDATE or DELETE without WHERE asks on every connection,
			// as a production write does; the exact SQL confirmed for it
			// lets it run. The rendered SQL is what is checked.
			production := asksFirst(cell, access, p)
			everyRow := len(engine.Unbounded(d, sql)) > 0
			cr.NeedsConfirmation, cr.everyRow = production || everyRow && !mayEveryRow(cell, access, p), everyRow
			if req.Preview {
				cr.Status = "preview"
				cr.SQL, cr.Args = sql, args
				return nil
			}
			if cr.NeedsConfirmation && req.Confirmations[cell.Path] != cr.Confirmation {
				cr.Status = "confirmation_required"
				cr.SQL, cr.Args = sql, args
				if production {
					return errors.New("confirm the exact SQL and parameters before running this production cell")
				}
				return errors.New("UPDATE or DELETE without WHERE changes every row; confirm the exact SQL before running this cell")
			}
		}
		maxRows, ceiling := cell.MaxRows, 10000
		if whole[cell.Path] {
			ceiling = 0
			if maxRows == 0 {
				maxRows = -1
			}
		}
		result, err = s.execute(ctx, fresh, g, password, execInput{SQL: sql, Args: args, QueryID: run.ID + ":" + cell.ID, Confirm: cell.Write, ReadOnly: !cell.Write, Rows: maxRows, MaxRows: ceiling, Skip: req.Skip[cell.Path], TimeoutSec: cell.TimeoutSec, Source: run.Source})
		if err != nil {
			return err
		}
		if msg := result.FirstError(); msg != "" {
			return errors.New(msg)
		}
		// Only the final row result is exposed to dependent cells. Typed
		// values are preserved; output visibility is independent of this.
		values[cell.Path], partial[cell.Path] = lastRows(result)
		return nil
	}()
	cr.DurationMS = time.Since(cellStart).Milliseconds()
	if result != nil {
		cr.Rows = result.TotalRows()
	}
	// What a program printed is no row of it.
	if cell.Program != nil {
		cr.Rows = int64(len(cellRows(values, cell.Path)))
	}
	// The rows a transfer skipped are not among those it wrote.
	if cell.Transfer != nil && result != nil && len(result.Results) > 0 {
		cr.Rows = result.Results[0].RowsAffected
	}
	// The result of a sink lists its requests, not the rows it sent.
	if cell.Sink != nil {
		cr.Rows = 0
		if cr.HTTP != nil {
			cr.Rows = cr.HTTP.Rows
		}
	}
	if cell.Output {
		cr.Result = result
	}
	if result != nil {
		encoded, encodeErr := json.Marshal(result)
		size, budget := len(encoded), s.notebookCfg().MaxOutputBytes
		if sc.calledBy != "" && size <= budget && x.outputBytes+size > budget {
			// The program has the rows of a cell it ran; only showing them
			// ends with the budget.
			cr.Result, size = nil, 0
		}
		x.outputBytes += size
		if encodeErr != nil || x.outputBytes > budget {
			err = &programStop{errors.New("notebook result budget exceeded; lower row limits or narrow the SQL")}
			cr.Result = nil
		}
	}
	if err != nil {
		cr.Error = notebookPublicError(user, err)
		if cr.Status != "confirmation_required" {
			cr.Status = "failed"
		}
		if ctx.Err() != nil {
			cr.Status = "cancelled"
		}
		if sc.calledBy == "" {
			x.out.Status, x.out.Error = cr.Status, cr.Error
		}
	}
	x.end(&cr)
	x.record(cr)
	return cr, result, err
}

// access checks, before a cell runs, that the user, the token, the notebook
// and the grants still allow it.
func (x *notebookRunner) access(ctx context.Context, cell notebook.Cell, preview bool) (*store.User, cellGrants, error) {
	s, user, n, p, caller := x.s, x.user, x.n, x.p, x.p.caller
	fresh, err := s.store.GetUser(ctx, user.ID)
	if err != nil || fresh.Disabled {
		return nil, cellGrants{}, errors.New("user is disabled or removed")
	}
	if !s.notebooksAllowed(ctx, fresh) {
		return nil, cellGrants{}, errNotebooksOff
	}
	if caller != nil {
		// Recheck authentication between cells, by the token's row:
		// an OAuth client refreshing gives it a new hash and expiry,
		// which a long run must not read as a revocation. The run goes
		// on while the token or its refresh is still valid. Revocation
		// does not retroactively undo a cell already running.
		t, err := s.store.GetAccessToken(ctx, user.ID, caller.token.ID)
		if err != nil {
			return nil, cellGrants{}, errors.New("access token revoked")
		}
		now := time.Now().UnixMilli()
		if t.ExpiresAt > 0 && now >= t.ExpiresAt && (t.RefreshExpiresAt == 0 || now >= t.RefreshExpiresAt) {
			return nil, cellGrants{}, errors.New("access token expired")
		}
	}
	current, err := s.store.GetNotebook(ctx, fresh, n.ID, false)
	if err != nil {
		return nil, cellGrants{}, errors.New("notebook access revoked")
	}
	if current.Permission == "view" {
		return nil, cellGrants{}, errors.New("notebook execution permission revoked")
	}
	access, err := s.cellAccess(ctx, fresh, cell, p, preview)
	if err != nil {
		return nil, cellGrants{}, err
	}
	return fresh, access, nil
}

// skippedRowsResult shows the rows a transfer skipped, first the error of
// each, then the values it tried to insert.
// transferSource is what a transfer writes: the rows of a query, or those a
// program gives.
type transferSource struct {
	sql  string
	args []any
	rows []map[string]any
}

// shownRows is how many given rows a preview and a confirmation show.
const shownRows = 3

func (x *notebookRunner) transfer(ctx context.Context, user *store.User, cell notebook.Cell, access cellGrants, src transferSource, req notebookRunRequest, cr *notebookCellResult) (*engine.ExecResult, error) {
	s, p, dst := x.s, x.p, access.dst
	given := src.rows != nil
	target := *cell.Transfer
	// A program that writes in parts empties the table once, not before
	// every part.
	target.Wipe = target.Wipe && (!given || !x.wiped[cell.ID])

	// Wiping the target deletes every row there first, which asks as a
	// DELETE without WHERE does.
	production := asksFirst(cell, access, p)
	cr.NeedsConfirmation, cr.everyRow = production || target.Wipe && !mayEveryRow(cell, access, p), target.Wipe
	config, _ := json.Marshal(target)
	where := "\n-- Transfer target: " + dst.Connection.Name + " / " + target.Schema + " / " + target.Table + "\n-- Settings: " + string(config)
	shown := src.sql + where
	cr.Confirmation = confirmationDigest(cell.ConnectionID, src.sql+string(config), src.args)
	if given && (cr.NeedsConfirmation || req.Preview) {
		all, err := json.Marshal(src.rows)
		if err != nil {
			return nil, err
		}
		cr.Confirmation = confirmationDigest(dst.Connection.ID, string(config)+string(all), nil)
		shown = "-- " + strconv.Itoa(len(src.rows)) + " rows given by the program" + where
		for i, row := range src.rows {
			if i == shownRows {
				shown += "\n…"
				break
			}
			line, _ := json.Marshal(row)
			shown += "\n" + cut(string(line), previewBody)
		}
	}
	if req.Preview {
		cr.Status, cr.SQL, cr.Args = "preview", shown, src.args
		return nil, nil
	}
	if cr.NeedsConfirmation && req.Confirmations[cell.Path] != cr.Confirmation {
		cr.Status, cr.SQL, cr.Args = "confirmation_required", shown, src.args
		if production {
			return nil, errors.New("confirm the transfer before writing to this production database")
		}
		return nil, errors.New("the transfer deletes every row of " + target.Table + " first; confirm it before running this cell")
	}

	// A file database lets no write pass while a loop still reads it.
	if t := dst.Connection.DBType; given && x.streams[dst.Connection.ID] > 0 && (t == "sqlite" || t == "duckdb") {
		return nil, errors.New("ctx.batches still reads this SQLite or DuckDB database, which cannot be written meanwhile; read it with ctx.run or ctx.cells, or collect the rows and write them after the loop")
	}

	call := engine.QueryTransferRequest{SQL: src.sql, Args: src.args, Target: target, Timeout: s.runTimeout(dst.Connection, cell.TimeoutSec)}
	var from *store.Connection
	if given {
		call.Given = true
		call.Columns, call.Rows = rowValues(src.rows)
	} else {
		from = access.src.Connection
		call.SourceTimeout = s.runTimeout(from, cell.TimeoutSec)
	}
	tr, err := s.engine.QueryTransfer(ctx, from, access.srcPassword, dst.Connection, access.dstPassword, call)
	var rows, ms int64
	if tr != nil {
		rows, ms = tr.Inserted, tr.DurationMS
	}
	auditCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	if from != nil {
		s.log(auditCtx, user, from, engine.Redact(src.sql), err, rows, ms, x.run.Source)
	}
	s.log(auditCtx, user, dst.Connection, "-- query transfer into "+target.Schema+"."+target.Table, err, rows, ms, x.run.Source)
	if err != nil {
		return nil, err
	}
	if target.Wipe {
		x.wiped[cell.ID] = true
	}
	result := &engine.ExecResult{Committed: true, Transactional: true, DurationMS: ms, Results: []*engine.ResultSet{{Kind: "exec", RowsAffected: rows, DurationMS: ms, Statement: "-- transferred rows; skipped: " + strconv.FormatInt(tr.Skipped, 10)}}}
	if skipped := skippedRowsResult(tr); skipped != nil {
		result.Results = append(result.Results, skipped)
	}
	return result, nil
}

// rowValues turns rows, which all have the same columns, into a list of
// columns and their values.
func rowValues(rows []map[string]any) ([]string, [][]any) {
	if len(rows) == 0 {
		return nil, nil
	}
	columns := slices.Sorted(maps.Keys(rows[0]))
	out := make([][]any, len(rows))
	for i, row := range rows {
		values := make([]any, len(columns))
		for j, c := range columns {
			values[j] = row[c]
		}
		out[i] = values
	}
	return columns, out
}

func skippedRowsResult(tr *engine.QueryTransferResult) *engine.ResultSet {
	if tr == nil || len(tr.SkippedRows) == 0 {
		return nil
	}
	width := 0
	for _, r := range tr.SkippedRows {
		width = max(width, len(r.Values))
	}
	columns := []engine.Column{{Name: "error", Type: "text"}}
	for i := range width {
		columns = append(columns, engine.Column{Name: "value_" + strconv.Itoa(i+1)})
	}
	rows := make([][]any, 0, len(tr.SkippedRows))
	for _, r := range tr.SkippedRows {
		row := make([]any, 1+width)
		row[0] = r.Error
		copy(row[1:], r.Values)
		rows = append(rows, row)
	}
	statement := "-- skipped rows"
	if tr.Skipped > int64(len(rows)) {
		statement += "; the first " + strconv.Itoa(len(rows)) + " of " + strconv.FormatInt(tr.Skipped, 10)
	}
	return &engine.ResultSet{Kind: "rows", Statement: statement, Columns: columns, Rows: rows, Truncated: tr.Skipped > int64(len(rows))}
}

func notebookRunMetadata(out notebookResult) notebookResult {
	meta := out
	if meta.Error != "" {
		meta.Error = "run failed; database details are available in the query log"
	}
	meta.Cells = make([]notebookCellResult, len(out.Cells))
	for i, c := range out.Cells {
		msg := ""
		if c.Error != "" {
			msg = "cell failed; inspect the foreground response or query log"
		}
		meta.Cells[i] = notebookCellResult{Path: c.Path, Status: c.Status, Error: msg, DurationMS: c.DurationMS, CalledBy: c.CalledBy, Connection: c.Connection, StartedAt: c.StartedAt, Rows: c.Rows, HTTP: c.HTTP, Batches: c.Batches, Omitted: c.Omitted}
	}
	return meta
}
