package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func (s *Server) mcpRunNotebook(ctx context.Context, req *mcp.CallToolRequest, in runNotebookIn) (*mcp.CallToolResult, runNotebookOut, error) {
	caller, n, err := s.mcpNotebook(ctx, req, in.Notebook, "run")
	if err != nil {
		return nil, runNotebookOut{}, err
	}

	doc, version := n.Document, n.Version

	if in.Published {
		if n.Published == nil {
			return nil, runNotebookOut{}, fmt.Errorf("notebook %q is not published", n.Path)
		}

		doc, version = *n.Published, n.PublishedVersion
	} else if in.Version > 0 && in.Version != n.Version {
		return nil, runNotebookOut{}, fmt.Errorf("notebook %q is now at version %d, not %d; call dataport_get_notebook", n.Path, n.Version, in.Version)
	}

	if in.Preview && in.Background {
		return nil, runNotebookOut{}, errors.New("preview cannot run in the background")
	}

	if in.MaxRows < 0 {
		return nil, runNotebookOut{}, errors.New("max_rows cannot be negative")
	}

	shape, err := s.shape(in.MaxCellChars, in.MaxBytes)
	if err != nil {
		return nil, runNotebookOut{}, err
	}

	run := notebookRunRequest{Version: version, Cell: in.Cell, Data: in.Inputs, Preview: in.Preview, Background: in.Background}
	if run.Data == nil {
		run.Data = map[string]any{}
	}

	inputs, _ := json.Marshal(run.Data)
	page := notebookPage{
		want:  mcpCursor{Kind: "notebook", User: caller.user.ID, Notebook: n.ID, Hash: hashOf(strconv.Itoa(version), strconv.FormatBool(in.Published), string(inputs))},
		shape: shape, maxRows: in.MaxRows, base: caller.base,
	}

	// The next page runs the cell again, with its dependencies, and skips
	// the rows already returned. Only reading plans are run again.
	if in.Cursor != "" {
		if in.Preview || in.Background {
			return nil, runNotebookOut{}, errors.New("a cursor pages a foreground run; leave preview and background out")
		}

		c, err := s.readCursor(in.Cursor, "notebook", caller.user.ID)
		if err != nil {
			return nil, runNotebookOut{}, err
		}

		page.want.Cell = c.Cell
		if in.Cell != "" && in.Cell != c.Cell {
			return nil, runNotebookOut{}, fmt.Errorf("this cursor pages cell %q; pass that cell or none", c.Cell)
		}

		if _, err := s.openCursor(in.Cursor, page.want); err != nil {
			return nil, runNotebookOut{}, err
		}

		if !readingPlan(doc, c.Cell) {
			return nil, runNotebookOut{}, errors.New("cell " + c.Cell + " or a dependency writes; it cannot be paged by running it again")
		}

		run.Cell, page.cell, page.offset = c.Cell, c.Cell, c.Offset
		run.Skip = map[string]int{c.Cell: c.Offset}
	}

	page.reading = readingPlan(doc, run.Cell)

	policy := runPolicy{caller: caller, readOnly: caller.token.ReadOnly, noProductionWrites: !canElicit(req), source: "mcp"}

	// Production writes need the user's confirmation of the exact SQL and
	// values. A preview renders them without running any write; the real
	// run then only proceeds for the same SQL and values.
	if !in.Preview && !policy.readOnly && !policy.noProductionWrites {
		prod, err := s.planWritesProduction(ctx, caller.user, doc, run.Cell, policy)
		if err != nil {
			return nil, runNotebookOut{}, mcpNotebookError(err)
		}

		if prod {
			preview := run
			preview.Preview, preview.Background = true, false

			out, _, err := s.beginNotebookRun(ctx, caller.user, n, doc, version, preview, policy)
			if err != nil {
				return nil, runNotebookOut{}, mcpNotebookError(err)
			}

			if out.Status != "preview" {
				res, mout := s.mcpRunResult(n, out, page)

				return res, mout, nil
			}

			if run.Confirmations, err = s.confirmNotebookWrites(ctx, req, caller.user, n, doc, out, policy); err != nil {
				return nil, runNotebookOut{}, err
			}
		}
	}

	out, record, err := s.beginNotebookRun(ctx, caller.user, n, doc, version, run, policy)
	if err != nil {
		return nil, runNotebookOut{}, mcpNotebookError(err)
	}

	if out == nil {
		return nil, runNotebookOut{Instance: instanceName(caller.base), RunID: record.ID, Notebook: n.Path, Status: "running", Cells: []mcpCellRun{}}, nil
	}

	res, mout := s.mcpRunResult(n, out, page)

	return res, mout, nil
}

// planWritesProduction reports whether a run would write to a production
// connection.
func (s *Server) planWritesProduction(ctx context.Context, user *store.User, doc notebook.Document, cell string, p runPolicy) (bool, error) {
	plan, err := doc.Plan(cell, true)
	if err != nil {
		return false, err
	}

	for _, c := range plan {
		g, err := s.cellAccess(ctx, user, c, p, false)
		if err != nil {
			return false, err
		}

		if needsConfirmation(c, g) || changesEveryRow(c, g) {
			return true, nil
		}
	}

	return false, nil
}

// confirmNotebookWrites shows the user every production write of a preview
// and returns the confirmations of the ones they accepted.
func (s *Server) confirmNotebookWrites(ctx context.Context, req *mcp.CallToolRequest, user *store.User, n *store.Notebook, doc notebook.Document, preview *notebookResult, p runPolicy) (map[string]string, error) {
	cells := map[string]notebook.Cell{}
	for _, c := range doc.Cells {
		cells[c.Path] = c
	}

	var (
		b             strings.Builder
		confirmations = map[string]string{}
	)

	for _, c := range preview.Cells {
		if c.Confirmation == "" {
			continue
		}

		cell := cells[c.Path]

		g, err := s.cellAccess(ctx, user, cell, p, false)
		if err != nil || !c.NeedsConfirmation {
			continue
		}

		why := "production database"
		if !needsConfirmation(cell, g) {
			why = "UPDATE or DELETE without WHERE, changes every row"
		}

		confirmations[c.Path] = c.Confirmation
		fmt.Fprintf(&b, "\n\ncell %s on %q (%s):\n%s", c.Path, g.src.Connection.Name, why, c.SQL)

		if len(c.Args) > 0 {
			args, _ := json.Marshal(c.Args)
			fmt.Fprintf(&b, "\nvalues: %s", args)
		}
	}

	shown := b.String()
	if len(shown) > 6000 {
		shown = shown[:6000] + "\n…"
	}

	if len(confirmations) == 0 {
		return confirmations, nil
	}

	msg := fmt.Sprintf("Notebook %q has writes that need your confirmation. Run these statements?%s", n.Name, shown)
	if err := elicitConfirmation(ctx, req, msg, "Run these statements"); err != nil {
		return nil, err
	}

	return confirmations, nil
}

// notebookPage is how a run's rows go back: their shape, the cursor that
// pages them and, for a page after the first, the cell paged.
type notebookPage struct {
	want    mcpCursor
	shape   mcpShape
	maxRows int
	base    string
	// cell and offset are set on a page after the first.
	cell   string
	offset int
	// reading is set when the plan run writes nothing, so it may run again.
	reading bool
}

// readingPlan reports whether running cell (or every cell) writes nothing.
func readingPlan(doc notebook.Document, cell string) bool {
	plan, err := doc.Plan(cell, true)
	if err != nil {
		return false
	}

	for _, c := range plan {
		if c.Write || c.Transfer != nil {
			return false
		}
	}

	return true
}

func (s *Server) mcpRunResult(n *store.Notebook, out *notebookResult, page notebookPage) (*mcp.CallToolResult, runNotebookOut) {
	rows := s.mcpRowLimit(page.maxRows)

	mout := runNotebookOut{
		Instance: instanceName(page.base), RunID: out.ID, Notebook: n.Path, Status: out.Status, Error: out.Error, DurationMS: out.DurationMS,
		Cells: []mcpCellRun{}, RowLimit: rows,
	}

	for _, c := range out.Cells {
		// A later page returns the paged cell; its dependencies ran again
		// only to feed it.
		if page.cell != "" && c.Path != page.cell {
			continue
		}

		cr := mcpCellRun{Path: c.Path, Status: c.Status, Error: c.Error, DurationMS: c.DurationMS, SQL: c.SQL, Args: c.Args}

		if c.Result != nil {
			cr.Committed = c.Result.Committed

			pageable := rowResults(c.Result.Results) == 1 && page.reading && out.Status == "completed"

			for _, rs := range c.Result.Results {
				capped := *rs
				if len(capped.Rows) > rows {
					capped.Rows, capped.Truncated = capped.Rows[:rows], true
				}

				r := toShapedResult(&capped, page.shape)
				if c.Path == page.cell {
					r.Offset = page.offset
				}

				if r.Truncated && rs.Error == "" && pageable {
					cur := page.want
					cur.Cell, cur.Offset = c.Path, r.Offset+len(r.Rows)
					r.NextCursor, _ = s.sealCursor(cur)
				}

				cr.Results = append(cr.Results, r)
			}
		}

		mout.Cells = append(mout.Cells, cr)
	}

	switch out.Status {
	case "failed", "cancelled", "confirmation_required":
		msg := "notebook run " + out.Status
		if out.Error != "" {
			msg += ": " + out.Error
		}

		return mcpToolError(mout, msg), mout
	}

	return nil, mout
}

// mcpOwnRun returns a run of the notebook started by the caller; admins may
// reach every run.
func (s *Server) mcpOwnRun(ctx context.Context, caller *mcpCaller, n *store.Notebook, id string) (*store.NotebookRun, error) {
	run, err := s.ownNotebookRun(ctx, caller.user, n, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("unknown run %q for notebook %q", id, n.Path)
	}

	return run, err
}

func toMCPRunInfo(run *store.NotebookRun) mcpRunInfo {
	out := mcpRunInfo{ID: run.ID, Status: run.Status, Version: run.Version, Source: run.Source, CreatedAt: run.CreatedAt, UpdatedAt: run.UpdatedAt}

	var info notebookResult
	if err := json.Unmarshal(run.Info, &info); err == nil {
		out.Error, out.DurationMS = info.Error, info.DurationMS

		for _, c := range info.Cells {
			out.Cells = append(out.Cells, mcpCellRun{Path: c.Path, Status: c.Status, Error: c.Error, DurationMS: c.DurationMS})
		}
	}

	if run.CancelRequested && run.Status == "running" {
		out.Status = "stopping"
	}

	return out
}
