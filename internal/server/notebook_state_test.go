package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestProgramWritesRowsAndRemembers(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	ctx := context.Background()
	files := t.TempDir()
	dbs := map[string]*sql.DB{}
	for name, ddl := range map[string]string{
		"src": "CREATE TABLE t (id INTEGER, name TEXT); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 250) INSERT INTO t SELECT i, ' n' || i FROM n",
		"dst": "CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, at TIMESTAMP, extra TEXT DEFAULT 'd'); INSERT INTO t (id, name) VALUES (900, 'old')",
	} {
		d, err := sql.Open("sqlite", filepath.Join(files, name+".db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		if _, err := d.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		dbs[name] = d
	}
	if err := engine.ConfigureFiles(files); err != nil {
		t.Fatal(err)
	}
	conn := map[string]string{}
	for name := range dbs {
		conn[name] = addAPI(t, env, name, "", func(c *store.Connection) {
			c.DBType, c.Host, c.Database, c.Options = "sqlite", "", name+".db", map[string]string{}
		})
	}
	count := func(where string) (n int) {
		t.Helper()
		if err := dbs["dst"].QueryRow("SELECT count(*) FROM t WHERE " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	source := notebook.Cell{Path: "source", Manual: true, Template: true, ConnectionID: conn["src"], SQL: "SELECT id, name FROM t WHERE id > {{ param .data.last }} ORDER BY id"}
	write := func(wipe bool) notebook.Cell {
		return notebook.Cell{Path: "write", Manual: true, Write: true, Transfer: &notebook.Transfer{ConnectionID: conn["dst"], Table: "t", Batch: 40, Wipe: wipe, Given: true, SkipError: "UNIQUE"}}
	}
	save := func(path, code string, wipe bool) store.Notebook {
		t.Helper()
		n := saveNote(t, env, path, source, write(wipe), programCell(code, false, "source", "write"))
		n.Document.Parameters = []notebook.Parameter{{Name: "last", Type: "number", Default: json.RawMessage("0")}}
		if err := env.st.SaveNotebook(ctx, &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	const code = `
def run(ctx):
    done = 0
    for rows in ctx.batches("source", size=100, data={"last": ctx.state.get("last", 0)}):
        res = ctx.run("write", rows=[{"id": r["id"], "name": r["name"].strip(), "at": "2026-01-02 03:04:05"} for r in rows])
        if not res.ok:
            fail(res.error)
        done += res.count
        ctx.state["last"] = rows[-1]["id"]
        STEP
    print("done", done, "last", ctx.state.get("last"))
    return [{"done": done}]
`
	n := save("load", strings.Replace(code, "STEP", "pass", 1), true)
	if out := runNote(t, env, n, notebookRunRequest{Preview: true}, 200); count("1=1") != 1 || !strings.Contains(out.Cells[len(out.Cells)-1].SQL, "100 rows given") {
		t.Fatalf("%+v", out)
	}
	// Emptying the table asks once, and it is emptied once for the run.
	out := runNote(t, env, n, notebookRunRequest{AllowWrites: true}, 200)
	if count("1=1") != 250 || count("name = 'n7' AND extra = 'd' AND at IS NOT NULL") != 1 {
		t.Fatalf("%d %+v", count("1=1"), out)
	}
	if last := out.Cells[len(out.Cells)-1]; last.Path != "main" || last.Result.Results[0].Rows[0][0] != 250.0 {
		t.Fatalf("%+v", last)
	}
	state := func(n store.Notebook) string {
		t.Helper()
		values, _, _, err := env.srv.notebookState(ctx, n.ID)
		if err != nil {
			t.Fatal(err)
		}
		return mustJSON(values)
	}
	if state(n) != `{"last":250}` {
		t.Fatal(state(n))
	}
	sealed, _, _, _ := env.st.NotebookState(ctx, n.ID)
	if sealed == "" || strings.Contains(sealed, "last") {
		t.Fatal("the state is not sealed", sealed)
	}
	// Nothing new: nothing is written, nor emptied.
	runNote(t, env, n, notebookRunRequest{AllowWrites: true}, 200)
	if count("1=1") != 250 {
		t.Fatal(count("1=1"))
	}
	// What a run printed is kept for who ran it, sealed.
	lines := env.srv.runOutput(ctx, out.ID)
	if len(lines) != 1 || lines[0].Text != "done 250 last 250" || lines[0].Cell != "main" || lines[0].At == 0 {
		t.Fatalf("%+v", lines)
	}
	if raw, _ := env.st.NotebookRunOutput(ctx, out.ID); strings.Contains(raw, "done") {
		t.Fatal("the output is not sealed")
	}

	// A failed run forgets what it did not save itself.
	bad := strings.Replace(code, "STEP", "if rows[-1]['id'] == 200:\n            fail('x')", 1)
	n = save("fails", bad, false)
	if out := runNote(t, env, n, notebookRunRequest{}, 422); state(n) != "{}" || !strings.Contains(out.Error, "x") {
		t.Fatal(state(n), out.Error)
	}
	// Rows already there are skipped and told apart from those written.
	if _, err := dbs["dst"].Exec("DELETE FROM t WHERE id = 5"); err != nil {
		t.Fatal(err)
	}
	n = save("saves", strings.Replace(bad, "if rows", "ctx.save_state()\n        print('part', res.count, len(res.rows))\n        if rows", 1), false)
	out = runNote(t, env, n, notebookRunRequest{}, 422)
	if state(n) != `{"last":200}` || count("id = 5") != 1 {
		t.Fatal(state(n), count("id = 5"))
	}
	if lines := env.srv.runOutput(ctx, out.ID); len(lines) != 2 || lines[0].Text != "part 1 99" {
		t.Fatalf("%+v", lines)
	}

	// Without anything remembered, the target itself tells what is new.
	if _, err := dbs["dst"].Exec("DELETE FROM t WHERE id > 240"); err != nil {
		t.Fatal(err)
	}
	next := source
	next.Dependencies, next.SQL = []string{"last"}, "SELECT id, name FROM t WHERE id > {{ param (index .cells.last 0).id }} ORDER BY id"
	n = saveNote(t, env, "asks", notebook.Cell{Path: "last", Manual: true, ConnectionID: conn["dst"], SQL: "SELECT COALESCE(MAX(id), 0) AS id FROM t"}, next, write(false),
		programCell("def run(ctx):\n  return [{'n': ctx.run('write', rows=rows).count} for rows in ctx.batches('source')]", false, "source", "write"))
	out = runNote(t, env, n, notebookRunRequest{}, 200)
	if last := out.Cells[len(out.Cells)-1]; count("1=1") != 250 || last.Result.Results[0].Rows[0][0] != 10.0 {
		t.Fatalf("%d %+v", count("1=1"), last)
	}

	// A file that is being read says so rather than wait for a lock.
	n = save("same", "def run(ctx):\n  for rows in ctx.batches('source'):\n    fail(ctx.run('write', rows=rows).error)", false)
	n.Document.Cells[1].Transfer.ConnectionID = conn["src"]
	if err := env.st.SaveNotebook(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if out := runNote(t, env, n, notebookRunRequest{}, 422); !strings.Contains(out.Error, "still reads") {
		t.Fatal(out.Error)
	}
	runNote(t, env, n, notebookRunRequest{Cell: "write"}, 422)
}

func TestNotebookStateConflictsAndAccess(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	ctx := context.Background()
	n := saveNote(t, env, "s", programCell("def run(ctx):\n  ctx.state['n'] = ctx.state.get('n', 0) + 1", false))
	s := env.srv
	base := map[string]any{}
	if err := s.changeState(ctx, n.ID, base, map[string]any{"a": 1}); err != nil {
		t.Fatal(err)
	}
	// Runs that change different keys both keep theirs; the same key does not
	// silently go back.
	if err := s.changeState(ctx, n.ID, base, map[string]any{"b": 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.changeState(ctx, n.ID, base, map[string]any{"a": 3}); err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatal(err)
	}
	if err := s.changeState(ctx, n.ID, base, map[string]any{"c": strings.Repeat("x", maxNotebookState)}); err == nil {
		t.Fatal("no limit")
	}
	runNote(t, env, n, notebookRunRequest{}, 200)

	call := func(user *store.User, method, body string, code int) notebookStateView {
		t.Helper()
		r := httptest.NewRequest(method, "/", strings.NewReader(body))
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, user))
		r.SetPathValue("note", n.ID)
		w := httptest.NewRecorder()
		s.notebookStateAction(w, r)
		if w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
		var v notebookStateView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return v
	}
	v := call(env.alice, "GET", "", 200)
	if mustJSON(v.Values) != `{"a":1,"b":2,"n":1}` || v.Version != 3 {
		t.Fatalf("%+v", v)
	}
	call(env.alice, "PUT", `{"values":{"n":10},"version":2}`, 409)
	call(env.alice, "PUT", `{"values":{"n":10},"version":3}`, 200)
	runNote(t, env, n, notebookRunRequest{}, 200)
	if v := call(env.alice, "GET", "", 200); mustJSON(v.Values) != `{"n":11}` {
		t.Fatalf("%+v", v)
	}
	privateNotebooks(t, env)
	if err := env.st.SetNotebookAccess(ctx, n.ID, []store.NotebookAccess{{SubjectType: store.SubjectUser, SubjectID: env.bob.ID, Permission: "run"}}); err != nil {
		t.Fatal(err)
	}
	call(env.bob, "GET", "", 403)

	// Agents read it, and the user confirms a change.
	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	asked := ""
	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, &mcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = req.Params.Message
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: env.httpSrv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{raw, http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	tool := func(name string, args map[string]any) string {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_" + name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatal(err, mustJSON(res))
		}
		return mustJSON(res)
	}
	if out := tool("notebook_state", map[string]any{"notebook": "s"}); !strings.Contains(out, `"n":11`) || asked != "" {
		t.Fatal(out, asked)
	}
	tool("notebook_state", map[string]any{"notebook": "s", "values": map[string]any{}})
	if !strings.Contains(asked, `{"n":11}`) || len(call(env.alice, "GET", "", 200).Values) != 0 {
		t.Fatal(asked)
	}
	// An agent writes a program whose rows go into a table, and reads what
	// it printed.
	tool("save_notebook", map[string]any{"name": "given", "path": "given", "cells": []map[string]any{
		{"path": "write", "manual": true, "transfer": map[string]any{"connection": "shop", "table": "customers", "given": true}},
		{"path": "main", "program": map[string]any{"calls": []string{"write"}, "code": "def run(ctx):\n  print('hello')"}},
	}})
	if out := tool("get_notebook", map[string]any{"notebook": "given"}); !strings.Contains(out, `"given":true`) {
		t.Fatal(out)
	}
	tool("run_notebook", map[string]any{"notebook": "given"})
	runs, _ := env.st.ListAllNotebookRuns(ctx, store.NotebookRunFilter{Search: "given", Limit: 1})
	if out := tool("notebook_runs", map[string]any{"run": runs[0].ID}); !strings.Contains(out, `"text":"hello"`) {
		t.Fatal(out)
	}
}

func TestRunOutputKeepsTheEnd(t *testing.T) {
	o := &runOutput{}
	for range 5000 {
		o.add("main", strings.Repeat("x", 50))
	}
	o.add("main", "end")
	lines, ok := o.take()
	if !ok || len(lines) > 700 || lines[len(lines)-1].Text != "end" || !strings.Contains(lines[0].Text, "earlier lines") {
		t.Fatal(ok, len(lines), lines[0])
	}
	if _, ok := o.take(); ok {
		t.Fatal("saved again without a change")
	}
}
