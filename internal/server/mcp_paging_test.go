package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestMCPPaging(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	// 120 customers, more than the 50 rows of a page.
	res, err := env.srv.engine.Execute(ctx, shopConnection(t, env), "", engine.ExecRequest{
		SQL: "INSERT INTO customers WITH RECURSIVE n(i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM n WHERE i < 120) SELECT i, 'c' || i FROM n",
	})
	if err != nil || res.FirstError() != "" {
		t.Fatal(err, res.FirstError())
	}

	raw, h, err := auth.NewAccessToken()
	if err != nil {
		t.Fatal(err)
	}

	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: h}); err != nil {
		t.Fatal(err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)

	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   env.httpSrv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: raw, next: http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	call := func(name string, args map[string]any, out any) (bool, string) {
		t.Helper()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if res.StructuredContent != nil {
			data, _ := json.Marshal(res.StructuredContent)
			_ = json.Unmarshal(data, out)
		}

		text := ""
		if len(res.Content) > 0 {
			text = res.Content[0].(*mcp.TextContent).Text
		}

		return res.IsError, text
	}

	host := strings.TrimPrefix(env.httpSrv.URL, "http://")

	var conns listConnectionsOut
	call("dataport_list_connections", nil, &conns)

	if conns.Instance != host {
		t.Fatalf("instance %q, want %q", conns.Instance, host)
	}

	// Pages of 50 rows add up to the whole result, each starting where the
	// last one ended.
	query := "select id, name from customers order by id"
	args := map[string]any{"connection": "shop", "sql": query, "max_rows": 5000}

	var ids []float64

	for page := 0; ; page++ {
		var out queryOut
		if isErr, msg := call("dataport_query", args, &out); isErr {
			t.Fatalf("page %d: %s", page, msg)
		}

		r := out.Results[0]
		if out.RowLimit != 50 || out.Instance != host || r.Offset != len(ids) {
			t.Fatalf("page %d: row limit %d, instance %q, offset %d", page, out.RowLimit, out.Instance, r.Offset)
		}

		for _, row := range r.Rows {
			ids = append(ids, row[0].(float64))
		}

		if r.NextCursor == "" {
			if r.Truncated {
				t.Fatalf("page %d is cut without a cursor", page)
			}

			break
		}

		args["cursor"] = r.NextCursor
	}

	if len(ids) != 120 || ids[0] != 1 || ids[119] != 120 {
		t.Fatalf("paged %d rows: %v … %v", len(ids), ids[0], ids[len(ids)-1])
	}

	// A cursor only goes with the call it came from.
	var first queryOut
	call("dataport_query", map[string]any{"connection": "shop", "sql": query}, &first)

	cursor := first.Results[0].NextCursor
	if isErr, msg := call("dataport_query", map[string]any{"connection": "shop", "sql": "select * from customers", "cursor": cursor}, &queryOut{}); !isErr || !strings.Contains(msg, "other SQL") {
		t.Fatalf("cursor with other SQL: %v %s", isErr, msg)
	}

	if isErr, msg := call("dataport_query", map[string]any{"connection": "shop-prod", "sql": query, "cursor": cursor}, &queryOut{}); !isErr || !strings.Contains(msg, "another call") {
		t.Fatalf("cursor on another connection: %v %s", isErr, msg)
	}

	if isErr, msg := call("dataport_query", map[string]any{"connection": "shop", "sql": query, "cursor": "bm9wZQ"}, &queryOut{}); !isErr || !strings.Contains(msg, "another one") {
		t.Fatalf("foreign cursor: %v %s", isErr, msg)
	}

	// max_bytes cuts a page early, still with a cursor.
	var small queryOut
	call("dataport_query", map[string]any{"connection": "shop", "sql": query, "max_bytes": 100}, &small)

	if r := small.Results[0]; len(r.Rows) == 0 || len(r.Rows) >= 50 || r.NextCursor == "" {
		t.Fatalf("max_bytes page: %d rows, cursor %q", len(r.Rows), r.NextCursor)
	}

	// Long values are cut at 10 characters by default; -1 keeps them whole.
	long := "select name from customers where id = 2"

	var cut, whole queryOut
	call("dataport_query", map[string]any{"connection": "shop", "sql": long}, &cut)
	call("dataport_query", map[string]any{"connection": "shop", "sql": long, "max_cell_chars": -1}, &whole)

	if cut.Results[0].CellsTruncated != 1 || cut.MaxCellChars != 10 || len(whole.Results[0].Rows[0][0].(string)) != 50 || whole.Results[0].CellsTruncated != 0 {
		t.Fatalf("cells: cut %+v, whole %+v", cut.Results[0], whole.Results[0])
	}

	// A failed statement is a tool error that still carries a JSON body.
	res2, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_query", Arguments: map[string]any{"connection": "shop", "sql": "select nope from customers"}})
	if err != nil {
		t.Fatal(err)
	}

	if !res2.IsError || len(res2.Content) != 2 || !strings.HasPrefix(res2.Content[0].(*mcp.TextContent).Text, "statement failed:") ||
		!strings.Contains(res2.Content[1].(*mcp.TextContent).Text, `"error":"statement failed:`) {
		t.Fatalf("error result: %+v", res2)
	}

	// Notebooks page one cell at a time and are shared like any other.
	var nb mcpNotebook
	if isErr, msg := call("dataport_save_notebook", map[string]any{
		"name": "All", "path": "all", "cells": []map[string]any{{"path": "rows", "connection": "shop", "sql": query}},
	}, &nb); isErr {
		t.Fatal(msg)
	}

	if len(nb.SharedWith) != 1 || !nb.SharedWith[0].Everyone || nb.SharedWith[0].Permission != "edit" {
		t.Fatalf("a new notebook is shared with everyone: %+v", nb.SharedWith)
	}

	// Private only where an admin allows it, and only for a new one.
	secret := map[string]any{"name": "Mine", "path": "mine", "private": true, "cells": []map[string]any{{"path": "rows", "connection": "shop", "sql": query}}}
	if isErr, msg := call("dataport_save_notebook", secret, &mcpNotebook{}); !isErr || !strings.Contains(msg, "does not allow private notebooks") {
		t.Fatalf("private notebook where all are shared: %v %s", isErr, msg)
	}

	privateNotebooks(t, env)

	var mine mcpNotebook
	if isErr, msg := call("dataport_save_notebook", secret, &mine); isErr || len(mine.SharedWith) != 0 {
		t.Fatalf("private notebook: %s %+v", msg, mine.SharedWith)
	}

	if n, err := env.st.GetNotebook(ctx, env.bob, "mine", true); err == nil && n.Permission != "" {
		t.Fatalf("bob opens a private notebook: %q", n.Permission)
	}

	secret["notebook"], secret["version"] = "mine", mine.Version
	if isErr, msg := call("dataport_save_notebook", secret, &mcpNotebook{}); !isErr || !strings.Contains(msg, "new notebooks") {
		t.Fatalf("private on an update: %v %s", isErr, msg)
	}

	var nbIDs []float64

	nbArgs := map[string]any{"notebook": "all"}

	for page := 0; page < 10; page++ {
		var out runNotebookOut
		if isErr, msg := call("dataport_run_notebook", nbArgs, &out); isErr {
			t.Fatalf("notebook page %d: %s", page, msg)
		}

		r := out.Cells[0].Results[0]
		for _, row := range r.Rows {
			nbIDs = append(nbIDs, row[0].(float64))
		}

		if r.NextCursor == "" {
			break
		}

		nbArgs["cursor"] = r.NextCursor
	}

	if len(nbIDs) != 120 || nbIDs[119] != 120 {
		t.Fatalf("notebook paged %d rows", len(nbIDs))
	}
}

func TestMCPExportForeignLink(t *testing.T) {
	env := newMCPEnv(t, "")

	env.srv.settingsMu.Lock()
	env.srv.cfg.MCP.ExportEnabled = true
	env.srv.settingsMu.Unlock()

	exp := newExportClient(t, env)

	out, msg := exp.export(map[string]any{"connection": "shop", "sql": "select 1 as one", "format": "csv"})
	if msg != "" {
		t.Fatal(msg)
	}

	if out.Instance == "" {
		t.Fatalf("export names no instance: %+v", out)
	}

	key := out.URL[strings.LastIndex(out.URL, "/")+1:]
	tag, secret, _ := strings.Cut(key, ".")

	// A link of another instance is told apart from a used one.
	other := "00000000"
	if tag == other {
		other = "11111111"
	}

	code, _, body := exp.fetch(env.httpSrv.URL + "/mcp/export/" + other + "." + secret)
	if code != http.StatusNotFound || !strings.Contains(body, "did not make this download link") {
		t.Fatalf("foreign link: %d %s", code, body)
	}

	if code, _, _ := exp.fetch(out.URL); code != http.StatusOK {
		t.Fatalf("own link: %d", code)
	}

	if code, _, body := exp.fetch(out.URL); code != http.StatusGone || !strings.Contains(body, "used already") {
		t.Fatalf("used link: %d %s", code, body)
	}
}

func TestMCPExportRead(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	env.srv.settingsMu.Lock()
	env.srv.cfg.MCP.ExportEnabled = true
	env.srv.settingsMu.Unlock()

	res, err := env.srv.engine.Execute(ctx, shopConnection(t, env), "", engine.ExecRequest{
		SQL: "INSERT INTO customers WITH RECURSIVE n(i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM n WHERE i < 30000) SELECT i, 'customer number ' || i FROM n",
	})
	if err != nil || res.FirstError() != "" {
		t.Fatal(err, res.FirstError())
	}

	exp := newExportClient(t, env)

	out, msg := exp.export(map[string]any{"connection": "shop", "sql": "select id, name from customers order by id", "format": "csv", "delivery": "mcp"})
	if msg != "" {
		t.Fatal(msg)
	}

	if out.ExportID == "" || out.URL != "" {
		t.Fatalf("export: %+v", out)
	}

	var file []byte

	offset := int64(0)

	for range 2000 {
		r, msg := exp.read(map[string]any{"export_id": out.ExportID, "offset": offset, "length": 100_000})
		if msg != "" {
			t.Fatal(msg)
		}

		data, err := base64.StdEncoding.DecodeString(r.Data)
		if err != nil || int64(len(file)) != r.Offset {
			t.Fatalf("piece at %d: %v", r.Offset, err)
		}

		file = append(file, data...)

		if r.EOF {
			if r.Status != "done" || r.Size != int64(len(file)) || r.Rows != 30000 {
				t.Fatalf("last read: %+v", r)
			}

			break
		}

		if r.NextOffset == offset {
			time.Sleep(10 * time.Millisecond)
		}

		offset = r.NextOffset
	}

	lines := strings.Split(strings.TrimSpace(string(file)), "\n")
	if len(lines) != 30001 || lines[0] != "id,name" || lines[30000] != "30000,customer number 30000" {
		t.Fatalf("file has %d lines: %q … %q", len(lines), lines[0], lines[len(lines)-1])
	}

	// Another user does not see it.
	if _, err := env.st.GetMCPExport(ctx, env.bob.ID, out.ExportID); err == nil {
		t.Fatal("bob reads alice's export")
	}

	// A failed export says why.
	out, msg = exp.export(map[string]any{"connection": "shop", "sql": "select nope from customers", "format": "csv", "delivery": "mcp"})
	if msg == "" {
		for range 200 {
			if _, msg = exp.read(map[string]any{"export_id": out.ExportID}); msg != "" {
				break
			}

			time.Sleep(10 * time.Millisecond)
		}
	}

	if !strings.Contains(msg, "nope") {
		t.Fatalf("failed export: %q", msg)
	}
}

// Cells cut in rows that max_bytes dropped are not in the page, so they do
// not count as cut.
func TestShapedResultCountsReturnedCells(t *testing.T) {
	long := strings.Repeat("x", 50)
	rs := &engine.ResultSet{Kind: "rows", Columns: []engine.Column{{Name: "v"}}, Rows: [][]any{{long}, {long}, {long}}}

	r := toShapedResult(rs, mcpShape{cellChars: 10, maxBytes: 1})
	if len(r.Rows) != 1 || r.RowCount != 1 || !r.Truncated || r.CellsTruncated != 1 {
		t.Fatalf("page: %+v", r)
	}
}

// A cursor pages one reading cell: a production write elsewhere in the
// notebook neither runs it twice nor asks the user anything.
func TestMCPNotebookCursorWithProductionWrite(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	raw, h, err := auth.NewAccessToken()
	if err != nil {
		t.Fatal(err)
	}

	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: h}); err != nil {
		t.Fatal(err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, &mcp.ClientOptions{
		ElicitationHandler: func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			t.Error("the user was asked to confirm a read")

			return &mcp.ElicitResult{Action: "decline"}, nil
		},
	})

	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   env.httpSrv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: raw, next: http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })

	call := func(name string, args map[string]any, out any) {
		t.Helper()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		if res.IsError {
			t.Fatalf("%s: %s", name, res.Content[0].(*mcp.TextContent).Text)
		}

		data, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}

	call("dataport_save_notebook", map[string]any{"name": "Mixed", "path": "mixed", "cells": []map[string]any{
		{"path": "rows", "connection": "shop", "sql": "select id from customers order by id"},
		{"path": "fix", "connection": "shop-prod", "sql": "update customers set name = 'b' where id = 2", "write": true},
	}}, &mcpNotebook{})

	var first, second runNotebookOut
	call("dataport_run_notebook", map[string]any{"notebook": "mixed", "cell": "rows", "max_rows": 1}, &first)

	cursor := first.Cells[0].Results[0].NextCursor
	if cursor == "" {
		t.Fatalf("no cursor: %+v", first)
	}

	call("dataport_run_notebook", map[string]any{"notebook": "mixed", "max_rows": 1, "cursor": cursor}, &second)

	if len(second.Cells) != 1 || second.Cells[0].Results[0].Rows[0][0] != float64(2) {
		t.Fatalf("second page: %+v", second)
	}

	var runs notebookRunsOut
	call("dataport_notebook_runs", map[string]any{"notebook": "mixed"}, &runs)

	if len(runs.Runs) != 2 {
		t.Fatalf("two calls made %d runs: %+v", len(runs.Runs), runs.Runs)
	}
}

// Reading an export follows the server settings and reports what is stored.
func TestMCPExportReadLimits(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	setExport := func(on bool) {
		env.srv.settingsMu.Lock()
		env.srv.cfg.MCP.ExportEnabled = on
		env.srv.settingsMu.Unlock()
	}
	setExport(true)

	exp := newExportClient(t, env)

	// An export still being written, three chunks of 4 bytes and one of 1.
	e := &store.MCPExport{
		UserID: env.alice.ID, TokenID: exp.token.ID, ConnectionID: shopConnection(t, env).ID,
		Filename: "x.csv", Format: "csv", ChunkSize: 4, ExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	}
	if err := env.st.CreateMCPExport(ctx, e); err != nil {
		t.Fatal(err)
	}

	if r, msg := exp.read(map[string]any{"export_id": e.ID}); msg != "" || r.Size != 0 || r.Status != "running" || r.EOF {
		t.Fatalf("empty read: %s %+v", msg, r)
	}

	for i, data := range []string{"YWJjZA==", "ZWZnaA==", "aWprbA==", "bQ=="} {
		if err := env.st.AddMCPExportChunk(ctx, e.ID, i, data); err != nil {
			t.Fatal(err)
		}
	}

	for _, offset := range []int64{0, 8, 1000} {
		r, msg := exp.read(map[string]any{"export_id": e.ID, "offset": offset, "length": 2})
		if msg != "" || r.Size != 13 || r.NextOffset != offset+int64(r.Length) {
			t.Fatalf("running read at %d: %s %+v", offset, msg, r)
		}
	}

	if _, msg := exp.read(map[string]any{"export_id": e.ID, "offset": int64(math.MaxInt64)}); !strings.Contains(msg, "offset") {
		t.Fatalf("offset past any file: %q", msg)
	}

	// Turned off, files already made are not handed out either.
	setExport(false)

	if _, msg := exp.read(map[string]any{"export_id": e.ID}); !strings.Contains(msg, "turned exports for agents off") {
		t.Fatalf("read with exports off: %q", msg)
	}
}
