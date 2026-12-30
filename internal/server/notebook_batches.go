package server

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"time"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
)

// errBatchesDone ends a query whose loop stopped early.
var errBatchesDone = errors.New("no more batches wanted")

// inputs are the program's own with data over them.
func (h *programHost) inputs(data map[string]any) (map[string]any, error) {
	in := maps.Clone(h.req.Data)
	if in == nil {
		in = map[string]any{}
	}
	maps.Copy(in, data)
	return h.x.doc.Inputs(in)
}

// Batches reads a SQL cell while the program loops over it. The query stays
// open between the batches, and only one of them is held.
func (h *programHost) Batches(target string, data map[string]any, size int, groupBy string) iter.Seq2[[]map[string]any, error] {
	return func(yield func([]map[string]any, error) bool) {
		err := h.stream(target, data, size, groupBy, func(rows []map[string]any) bool { return yield(rows, nil) })
		if err != nil {
			yield(nil, fmt.Errorf("cell %s: %w", target, err))
		}
	}
}

// stream returns nil when the loop stopped, after which want may not be
// called again.
func (h *programHost) stream(target string, data map[string]any, size int, groupBy string, want func([]map[string]any) bool) error {
	x, ctx := h.x, h.ctx
	cell, ok := cellByPath(x.doc, target)
	if !ok || cell.Write || !cell.HasSQL() {
		return errors.New("only a read-only SQL cell can be read in batches; use ctx.run")
	}
	inputs, err := h.inputs(data)
	if err != nil {
		return err
	}
	steps, err := h.steps(cell, false)
	if err != nil {
		return err
	}
	needs := steps[:len(steps)-1]
	sc := notebookScope{
		req:    notebookRunRequest{Data: inputs, Preview: h.req.Preview, Confirmations: map[string]string{}},
		values: map[string]any{}, partial: map[string]bool{}, whole: wholeCells(needs), calledBy: h.cell.Path,
	}
	for _, step := range needs {
		if _, _, err := h.step(step, sc); err != nil {
			return err
		}
	}

	start := time.Now()
	cr := notebookCellResult{Path: target, CalledBy: h.cell.Path, Status: "completed", StartedAt: start.UnixMilli()}
	x.begin(&cr)
	stopped := false
	err = h.query(ctx, cell, sc, &cr, size, groupBy, func(rows []map[string]any) bool {
		stopped = !want(rows)
		return !stopped
	})
	cr.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		cr.Status, cr.Error = "failed", notebookPublicError(x.user, err)
		if ctx.Err() != nil {
			cr.Status = "cancelled"
		}
	}
	x.end(&cr)
	x.record(cr)
	if stopped {
		return nil
	}
	return err
}

func (h *programHost) query(ctx context.Context, cell notebook.Cell, sc notebookScope, cr *notebookCellResult, size int, groupBy string, want func([]map[string]any) bool) error {
	x, s := h.x, h.x.s
	fresh, access, err := x.access(ctx, cell, sc.req.Preview)
	if err != nil {
		return err
	}
	c := access.src.Connection
	cr.Connection = c.Name
	// The query holds a session while the loop runs other cells, which may
	// need one of the same pool.
	if x.streams[c.ID]+2 > s.engine.Limits(c).MaxOpen {
		return errors.New("reading in batches needs more connections in the pool of " + c.Name)
	}
	x.streams[c.ID]++
	defer func() { x.streams[c.ID]-- }()
	d, err := engine.DriverFor(c)
	if err != nil {
		return err
	}
	sql := cell.SQL
	var args []any
	if cell.Template {
		if sql, args, err = notebook.RenderContext(ctx, sql, sc.req.Data, sc.values, func(i int) string { return engine.Placeholder(d, i) }); err != nil {
			return err
		}
	}
	x.progress()

	var batch []map[string]any
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		// A long read does not outlive the access it started with.
		if cr.Batches > 0 {
			if _, _, err := x.access(ctx, cell, sc.req.Preview); err != nil {
				return err
			}
		}
		rows := batch
		batch = nil
		cr.Rows += int64(len(rows))
		cr.Batches++
		if !want(rows) {
			return errBatchesDone
		}
		return nil
	}
	var groups *notebook.Groups
	if groupBy != "" {
		groups = notebook.NewGroups(groupBy)
	}
	// group is where the last group of the batch begins. Whether it is whole
	// shows only with the row after it, so a batch goes out one row late.
	group := 0
	addGrouped := func(m map[string]any) error {
		begins, err := groups.Begins(m)
		if err != nil {
			return err
		}
		if begins {
			group = len(batch)
		}
		if batch = append(batch, m); len(batch) <= size {
			return nil
		}
		if group == 0 {
			return fmt.Errorf("group %s = %v has more rows than the size of %d", groupBy, m[groupBy], size)
		}
		rest := slices.Clone(batch[group:])
		batch = batch[:group]
		err = flush()
		batch, group = rest, 0
		return err
	}
	start := time.Now()
	err = s.engine.StreamQuery(ctx, c, access.srcPassword, engine.QueryTransferRequest{SQL: sql, Args: args, SourceTimeout: s.runTimeout(c, cell.TimeoutSec)}, func(columns []string, row []any) error {
		m := make(map[string]any, len(columns))
		for i, name := range columns {
			m[name] = engine.GridValue(row[i])
		}
		if groups != nil {
			return addGrouped(m)
		}
		if batch = append(batch, m); len(batch) < size {
			return nil
		}
		return flush()
	})
	if err == nil {
		err = flush()
	}
	if errors.Is(err, errBatchesDone) {
		err = nil
	}
	s.log(ctx, fresh, c, engine.Redact(sql), err, cr.Rows, time.Since(start).Milliseconds(), x.run.Source)
	return err
}

// ////////////////////////////////////////////
// progress of a run

// begin shows a cell as running until end.
func (x *notebookRunner) begin(cr *notebookCellResult) {
	x.active = append(x.active, cr)
	x.progress()
}

func (x *notebookRunner) end(cr *notebookCellResult) {
	for i, a := range x.active {
		if a == cr {
			x.active = append(x.active[:i], x.active[i+1:]...)
			return
		}
	}
}
