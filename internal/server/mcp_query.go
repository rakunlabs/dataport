package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/engine"
)

func (s *Server) mcpRun(ctx context.Context, req *mcp.CallToolRequest, name, sqlText string, maxRows int, readOnly bool, page pageIn) (*mcp.CallToolResult, queryOut, error) {
	if strings.TrimSpace(sqlText) == "" {
		return nil, queryOut{}, errors.New("sql is empty")
	}

	if len(sqlText) > maxSQLLength {
		return nil, queryOut{}, errors.New("sql is too long")
	}

	if maxRows < 0 {
		return nil, queryOut{}, errors.New("max_rows cannot be negative")
	}

	shape, err := s.shape(page.MaxCellChars, page.MaxBytes)
	if err != nil {
		return nil, queryOut{}, err
	}

	g, password, caller, err := s.mcpGrant(ctx, req, name)
	if err != nil {
		return nil, queryOut{}, err
	}

	if !readOnly {
		mode, err := s.mcpMode(ctx, caller, g)
		if err != nil {
			return nil, queryOut{}, err
		}

		if err := mcpAllows(mode, g, sqlText); err != nil {
			return nil, queryOut{}, err
		}
	}

	want := mcpCursor{Kind: "query", User: caller.user.ID, Connection: g.Connection.ID, Hash: hashOf(sqlText)}

	offset := 0

	if page.Cursor != "" {
		if !readOnly {
			return nil, queryOut{}, errors.New("cursors page reads; use " + mcpToolPrefix + "query")
		}

		c, err := s.openCursor(page.Cursor, want)
		if err != nil {
			return nil, queryOut{}, err
		}

		offset = c.Offset
	}

	rows := s.mcpRowLimit(maxRows)

	// The agent's row cap replaces the connection's default row count, which
	// is meant for the grid; the server's ceiling still applies.
	in := execInput{SQL: sqlText, ReadOnly: readOnly || caller.token.ReadOnly, Rows: rows, Skip: offset, Source: "mcp"}

	result, err := s.execute(ctx, caller.user, g, password, in)

	var confirm *confirmationError
	if errors.As(err, &confirm) {
		if err := confirmRun(ctx, req, g.Connection, sqlText, confirm); err != nil {
			return nil, queryOut{}, err
		}

		in.Confirm = true
		result, err = s.execute(ctx, caller.user, g, password, in)
	}

	if err != nil {
		return nil, queryOut{}, mcpEngineError(err)
	}

	out := queryOut{
		Instance: instanceName(caller.base), Connection: g.Connection.Name, Committed: result.Committed, DurationMS: result.DurationMS,
		RowLimit: min(rows, s.rowCeiling()), MaxCellChars: shape.cellChars,
	}

	pageable := rowResults(result.Results) == 1 && in.ReadOnly

	for _, rs := range result.Results {
		r := toShapedResult(rs, shape)
		r.Offset = offset

		if r.Truncated && rs.Error == "" && pageable {
			c := want
			c.Offset = offset + len(r.Rows)

			if r.NextCursor, err = s.sealCursor(c); err != nil {
				return nil, queryOut{}, err
			}
		}

		out.Results = append(out.Results, r)
	}

	slog.InfoContext(ctx, "mcp run", "user", caller.user.Username, "connection", g.Connection.Name, "read_only", readOnly,
		"statements", len(result.Results), "offset", offset, "duration_ms", result.DurationMS)

	// A failed statement is the model's to fix; report it as a tool error
	// with the result attached, so the error text is visible.
	if msg := result.FirstError(); msg != "" {
		return mcpToolError(out, "statement failed: "+msg), out, nil
	}

	return nil, out, nil
}

// mcpRowLimit is the rows one page returns: those asked for, within the
// agent's cap.
func (s *Server) mcpRowLimit(asked int) int {
	rows := s.mcpCfg().MaxRows
	if asked > 0 && (rows <= 0 || asked < rows) {
		rows = asked
	}

	if rows <= 0 {
		rows = s.rowCeiling()
	}

	return rows
}

// mcpToolError is a tool error that still carries the result as JSON
// after the message, so a script can tell an error from a result by
// isError and still read what ran.
func mcpToolError(out any, msg string) *mcp.CallToolResult {
	content := []mcp.Content{&mcp.TextContent{Text: msg}}

	if b, err := json.Marshal(map[string]any{"error": msg, "result": out}); err == nil {
		content = append(content, &mcp.TextContent{Text: string(b)})
	}

	return &mcp.CallToolResult{IsError: true, Content: content}
}

func (s *Server) mcpExplain(ctx context.Context, req *mcp.CallToolRequest, in explainIn) (*mcp.CallToolResult, explainOut, error) {
	if strings.TrimSpace(in.SQL) == "" || len(in.SQL) > maxSQLLength {
		return nil, explainOut{}, errors.New("sql is empty or too long")
	}

	g, password, caller, err := s.mcpGrant(ctx, req, in.Connection)
	if err != nil {
		return nil, explainOut{}, err
	}

	readOnly := g.ReadOnly || caller.token.ReadOnly

	// Analyzing a write is a write for the policy of the agent and for the
	// production prompt, though it is rolled back.
	if in.Analyze {
		if d, err := engine.DriverFor(g.Connection); err == nil {
			if risk := engine.Classify(d, in.SQL); risk != engine.RiskRead {
				if readOnly {
					return nil, explainOut{}, errors.New("analyze runs the statement; this access only analyzes reads")
				}

				mode, err := s.mcpMode(ctx, caller, g)
				if err != nil {
					return nil, explainOut{}, err
				}

				if err := mcpAllows(mode, g, in.SQL); err != nil {
					return nil, explainOut{}, err
				}

				if g.Connection.Production {
					if err := confirmProduction(ctx, req, g.Connection, in.SQL, risk); err != nil {
						return nil, explainOut{}, err
					}
				}
			}
		}
	}

	res, err := s.engine.Explain(ctx, g.Connection, password, engine.ExplainRequest{
		SQL:      in.SQL,
		Options:  engine.ExplainOptions{Analyze: in.Analyze, Verbose: in.Verbose, Costs: true, Timing: true},
		ReadOnly: readOnly,
		Timeout:  s.timeout(g.Connection),
		MaxRows:  s.mcpCfg().MaxRows * 10,
		UserID:   caller.user.ID,
	})

	entry := logEntry(caller.user, g.Connection, engine.Redact(in.SQL), "mcp")

	if res != nil {
		entry.SQL = engine.Redact(res.SQL)
	}

	if err != nil {
		failed(entry, "rejected", err)
	}

	s.audit(ctx, entry)

	if err != nil {
		return nil, explainOut{}, mcpEngineError(err)
	}

	return nil, explainOut{Connection: g.Connection.Name, SQL: res.SQL, Analyzed: res.Analyzed, Plan: toMCPResult(res.Result, 0)}, nil
}

func toMCPResult(rs *engine.ResultSet, maxChars int) mcpResult {
	out := mcpResult{
		Statement:    rs.Statement,
		RowCount:     len(rs.Rows),
		Truncated:    rs.Truncated,
		RowsAffected: rs.RowsAffected,
		DurationMS:   rs.DurationMS,
		Error:        rs.Error,
	}

	for _, c := range rs.Columns {
		out.Columns = append(out.Columns, c.Name)
		out.Types = append(out.Types, c.Type)
	}

	if rs.Kind != "rows" {
		return out
	}

	out.Rows = make([][]any, len(rs.Rows))

	for i, row := range rs.Rows {
		r := make([]any, len(row))

		for j, v := range row {
			v, cut := shortenCell(v, maxChars)
			if cut {
				out.CellsTruncated++
			}

			r[j] = v
		}

		out.Rows[i] = r
	}

	return out
}

// mcpEngineError hides the host and other connection details from the
// model, as the workspace does for regular users.
func mcpEngineError(err error) error {
	if errors.Is(err, engine.ErrNotSQL) {
		return errors.New("this connection runs no SQL; use the " + mcpToolPrefix + "vector_*, " + mcpToolPrefix + "document_* or " + mcpToolPrefix + "kv_* tools, as its kind in " +
			mcpToolPrefix + "list_connections says")
	}

	var connErr *engine.ConnError
	if errors.As(err, &connErr) {
		slog.Warn("target database unreachable", "error", err)

		if connErr.Auth && connErr.UserCredentials {
			return errors.New("the database refused the account; the user has to sign in again in dataport")
		}

		return errors.New("cannot reach the database, contact your administrator")
	}

	return err
}
