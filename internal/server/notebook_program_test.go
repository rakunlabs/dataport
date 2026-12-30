package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"github.com/rakunlabs/dataport/internal/engine"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func programCell(code string, email bool, calls ...string) notebook.Cell {
	return notebook.Cell{Path: "main", Program: &notebook.Program{Code: code, Calls: calls, Email: email}}
}

func givenSink(conn string) *notebook.Sink {
	return &notebook.Sink{ConnectionID: conn, Method: "POST", Path: "/v1/shop/import", Batch: 100, Given: true, Body: `{"dry_run": {{ .data.dry_run }}, "nodes": {{ .rows | json }}}`}
}

func TestNotebookProgram(t *testing.T) {
	env := newMCPEnv(t, "")
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	target := addAPI(t, env, "api", api.URL, nil)
	cells := func(code string) []notebook.Cell {
		main := programCell(code, false, "push", "one")
		main.Dependencies = []string{"rows"}
		return []notebook.Cell{
			{Path: "rows", ConnectionID: shop, SQL: "SELECT id, name FROM customers ORDER BY id"},
			{Path: "one", Manual: true, ConnectionID: shop, SQL: "SELECT {{ param .data.dry_run }} AS dry", Template: true},
			{Path: "push", Manual: true, Write: true, Sink: givenSink(target)},
			main,
		}
	}
	code := `
def run(ctx):
    print("start")
    picked = [{"id": r["id"]} for r in ctx.cells["rows"] if r["name"] == "Ada"]
    dry = ctx.run("one", data={"dry_run": False}).rows[0]["dry"]
    res = ctx.run("push", data={"dry_run": False}, rows=picked)
    return [{"ok": res.ok, "error": res.error, "sent": res.count, "dry": dry, "status": res.rows[0]["status"]}]
`
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "x", Path: "x", Document: notebook.Document{Cells: []notebook.Cell{{ID: "m", Path: "m", Enabled: true, Program: &notebook.Program{Code: "def run(ctx):\n  pass"}}}}})
	if w.Code != http.StatusForbidden {
		t.Fatal("programs are off but one was saved", w.Code)
	}
	env.srv.cfg.Notebook.Programs = true

	n := saveNote(t, env, "prog", cells(code)...)
	if !n.Document.Cells[3].Write {
		t.Fatal("a program that runs a write does not count as a write")
	}
	out := runNote(t, env, n, notebookRunRequest{}, 200)
	calls := api.take()
	if len(calls) != 1 || calls[0].body["dry_run"] != false || len(calls[0].body["nodes"].([]any)) != 1 {
		t.Fatalf("%+v", calls)
	}
	// Called cells are listed under the program; a manual cell ran once.
	var paths []string
	for _, c := range out.Cells {
		paths = append(paths, c.Path+"<"+c.CalledBy)
	}
	if strings.Join(paths, " ") != "rows< one<main push<main main<" {
		t.Fatal(paths)
	}
	main := out.Cells[3]
	if row, _ := json.Marshal(main.Result.Results[0].Rows[0]); string(row) != `[0,"",true,1,200]` && string(row) != `[false,"",true,1,200]` {
		t.Fatal(string(row))
	}
	if main.Rows != 1 || len(main.Result.Results) != 2 || main.Result.Results[1].Rows[0][0] != "start" {
		t.Fatalf("%+v", main.Result)
	}

	// The program handles a refusal; the run completes.
	api.refuse = "nodes"
	out = runNote(t, env, n, notebookRunRequest{}, 200)
	if out.Status != "completed" || out.Cells[2].Status != "failed" || !strings.Contains(out.Cells[3].Result.Results[0].Rows[0][1].(string), "validity overlaps") {
		t.Fatalf("%+v", out)
	}
	api.take()
	// A preview sends nothing.
	out = runNote(t, env, n, notebookRunRequest{Preview: true}, 200)
	if len(api.take()) != 0 || out.Status != "preview" || !strings.Contains(out.Cells[3].SQL, "/v1/shop/import") {
		t.Fatalf("%+v", out)
	}
	runNote(t, env, n, notebookRunRequest{Cell: "push"}, 422)

	many := saveNote(t, env, "many", cells("def run(ctx):\n  for i in range(500):\n    ctx.run('one')")...)
	if out := runNote(t, env, many, notebookRunRequest{}, 200); len(out.Cells) != keptCalls+2 || out.Cells[len(out.Cells)-1].Omitted != 500-keptCalls || out.Cells[0].Path != "rows" {
		t.Fatal(len(out.Cells), out.Cells[len(out.Cells)-1].Omitted)
	}
	// Showing the rows of called cells ends with the budget, not the run.
	env.srv.cfg.Notebook.MaxOutputBytes = 4000
	if out := runNote(t, env, many, notebookRunRequest{}, 200); out.Cells[len(out.Cells)-2].Result != nil {
		t.Fatal("results past the budget were kept")
	}
	env.srv.cfg.Notebook.MaxOutputBytes = 16 << 20

	// Who may not write to the target may not change what is sent there.
	grant := mustConnection(t, env.st, env.alice, "api")
	grant.Access = []store.Access{{SubjectType: "user", SubjectID: env.alice.ID, ReadOnly: true}}
	if err := env.st.UpdateConnection(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	n.Document.Cells[3].Program.Code += "\n# changed\n"
	b := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "copy", Path: "copy", Document: n.Document})
	if b.Code != http.StatusForbidden {
		t.Fatal(b.Code, b.Body.String())
	}
}

func TestProgramAsksForProductionWrites(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	api := newFakeAPI(t)
	target := addAPI(t, env, "prod", api.URL, func(c *store.Connection) { c.Production = true })
	n := saveNote(t, env, "ask", notebook.Cell{Path: "push", Manual: true, Write: true, Sink: givenSink(target)},
		programCell("def run(ctx):\n  for i in [1, 2]:\n    ctx.run('push', rows=[{'i': i}])", false, "push"))

	call := func(user *store.User, method, run string, body any, h http.HandlerFunc) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/", strings.NewReader(string(b)))
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, user))
		r.SetPathValue("note", n.ID)
		r.SetPathValue("run", run)
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	question := func(user *store.User) *runQuestion {
		var q *runQuestion
		_ = json.Unmarshal(call(user, "GET", "", nil, env.srv.notebookQuestion).Body.Bytes(), &q)
		return q
	}
	run := func(answers ...bool) notebookResult {
		t.Helper()
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- call(env.alice, "POST", "", notebookRunRequest{Version: n.Version}, env.srv.runNotebook)
		}()
		last := ""
		for _, allow := range answers {
			var q *runQuestion
			for range 200 {
				if q = question(env.alice); q != nil && q.Key != last {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if q == nil || q.Cell != "push" || !strings.Contains(q.SQL, `"i":`) {
				t.Fatalf("%+v", q)
			}
			last = q.Key
			if question(env.bob) != nil || call(env.bob, "POST", q.Run, map[string]any{"key": q.Key, "allow": true}, env.srv.answerNotebookQuestion).Code == 204 {
				t.Fatal("another user answered")
			}
			if w := call(env.alice, "POST", q.Run, map[string]any{"key": q.Key, "allow": allow}, env.srv.answerNotebookQuestion); w.Code != 204 {
				t.Fatal(w.Code, w.Body.String())
			}
		}
		var out notebookResult
		_ = json.Unmarshal((<-done).Body.Bytes(), &out)
		return out
	}
	if out := run(true, true); out.Status != "completed" || len(api.take()) != 2 || len(out.Cells) != 3 || out.Cells[0].Status != "completed" {
		t.Fatalf("%+v", out)
	}
	if out := run(true, false); out.Status != "failed" || !strings.Contains(out.Error, "not confirmed") || len(api.take()) != 1 {
		t.Fatalf("%+v", out)
	}
	// Nobody can answer a background run.
	if w := call(env.alice, "POST", "", notebookRunRequest{Version: n.Version, Background: true}, env.srv.runNotebook); w.Code != http.StatusForbidden {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestProgramEmailAndCSV(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	var bodies []string
	var types []string
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "id;x,name\n1,\"a\nb\"\n")
			return
		}
		bodies, types = append(bodies, string(b)), append(types, r.Header.Get("Content-Type"))
		_, _ = io.WriteString(w, `{"id":"f"}`)
	}))
	defer files.Close()
	target := addAPI(t, env, "files", files.URL, func(c *store.Connection) { c.Options["allow"] = "PUT /*\nGET /*" })

	n := saveNote(t, env, "csv",
		notebook.Cell{Path: "rows", ConnectionID: shop, SQL: "SELECT id, name FROM customers WHERE id = 1"},
		notebook.Cell{Path: "in", ConnectionID: target, Request: &notebook.Request{Path: "/in.csv", Format: "csv"}},
		notebook.Cell{Path: "out", Write: true, Sink: &notebook.Sink{ConnectionID: target, From: "rows", Method: "PUT", Path: "/out.csv", Batch: 1000000, Format: "csv", Columns: []string{"name", "id"}}})
	out := runNote(t, env, n, notebookRunRequest{}, 200)
	if len(bodies) != 1 || bodies[0] != "name,id\nAda,1\n" || !strings.HasPrefix(types[0], "text/csv") {
		t.Fatal(bodies, types)
	}
	if rows := out.Cells[1].Result.Results[0].Rows; len(rows) != 1 || rows[0][1] != "a\nb" {
		t.Fatalf("%+v", rows)
	}

	admin := &store.User{ID: "root", Username: "root", Role: store.RoleAdmin}
	if w := scheduleHTTP(t, env, admin, "PUT", "", map[string]any{"mail": "nightmail", "from": "dp@example.com", "nightmail_url": files.URL, "nightmail_key": "k", "program_to": []string{"@Example.com", "one@other.org"}}, env.srv.adminSetNotifications); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	bodies = nil
	mail := func(to string) notebookResult {
		n := saveNote(t, env, "mail-"+strings.NewReplacer("@", "-", ".", "-").Replace(to), programCell(`
def run(ctx):
    ctx.email(to=["`+to+`"], subject="Rapor", text="Merhaba", attachments={"r.csv": csv.encode([{"a": 1}])}, html="<b>" + html.escape("<1>") + "</b>")
`, true))
		code := 200
		if strings.HasSuffix(to, ".net") {
			code = 422
		}
		preview := runNote(t, env, n, notebookRunRequest{Preview: true}, code)
		if len(bodies) != 0 {
			t.Fatal("a preview sent an email")
		}
		if code == 200 && !strings.Contains(preview.Cells[0].SQL, "attachment r.csv") {
			t.Fatalf("%+v", preview)
		}
		return runNote(t, env, n, notebookRunRequest{}, code)
	}
	if out := mail("x@example.net"); len(bodies) != 0 || !strings.Contains(out.Error, "not among the recipients") {
		t.Fatalf("%+v", out)
	}
	out = mail("ops@example.com")
	if len(bodies) != 2 || out.Cells[0].Path != emailStep || out.Cells[0].CalledBy != "main" {
		t.Fatalf("%v %+v", bodies, out)
	}
	var file map[string]string
	_ = json.Unmarshal([]byte(bodies[0]), &file)
	if text, _ := base64.StdEncoding.DecodeString(file["content"]); string(text) != "a\n1\n" || file["contentType"] != "text/csv" {
		t.Fatal(file)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(bodies[1]), &sent)
	if sent["html"] != "<b>&lt;1&gt;</b>" || sent["text"] != "Merhaba" {
		t.Fatal(sent)
	}
	run, _ := env.st.GetNotebookRun(context.Background(), out.ID)
	if strings.Contains(string(run.Info), "ops@") || strings.Contains(string(run.Info), "Merhaba") {
		t.Fatal(string(run.Info))
	}
}

func TestNightmailLargeFile(t *testing.T) {
	env := newMCPEnv(t, "")
	size, name := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/v1/attachments/upload" {
			size, name = len(b), r.Header.Get("X-Nightmail-Filename")+" "+r.Header.Get("Content-Type")
		}
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}))
	defer srv.Close()
	key, _ := env.srv.cipher.Encrypt("k")
	cfg := notificationConfig{Mail: mailNightmail, From: "a@example.com", NightmailURL: srv.URL, NightmailKeyEnc: key}
	m := mailMessage{to: []string{"b@example.com"}, subject: "x", strict: true, files: []mailFile{{name: "a b.csv", contentType: "text/csv", content: make([]byte, 9<<20)}}}
	if err := env.srv.sendMail(context.Background(), cfg, m); err != nil || size != 9<<20 || name != "a%20b.csv text/csv" {
		t.Fatal(err, size, name)
	}
}

func TestProgramReadsInBatches(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	env.srv.cfg.Query.MaxRowsLimit = 100
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	target := addAPI(t, env, "api", api.URL, func(c *store.Connection) { c.Production = true })
	source := notebook.Cell{Path: "source", Manual: true, ConnectionID: shop, Template: true,
		SQL: "WITH RECURSIVE n(id) AS (SELECT 1 UNION ALL SELECT id+1 FROM n WHERE id < 1234) SELECT id, ' x ' AS name FROM n WHERE {{ param .data.dry_run }} = 0"}
	n := saveNote(t, env, "batches", source, notebook.Cell{Path: "push", Manual: true, Write: true, Sink: givenSink(target)}, programCell(guideProgram, false, "source", "push"))
	n.Document.Cells[1].Sink.Batch = 500
	if err := env.st.SaveNotebook(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	// One answer may allow every later write of the cell.
	asked := 0
	policy := runPolicy{source: "notebook", ask: func(context.Context, *store.NotebookRun, notebookCellResult) (bool, error) { asked++; return true, nil }}
	run := func(note store.Notebook) *notebookResult {
		t.Helper()
		out, _, err := env.srv.beginNotebookRun(context.Background(), env.alice, &note, note.Document, note.Version, notebookRunRequest{Data: map[string]any{"dry_run": false}}, policy)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	out := run(n)
	calls := api.take()
	if out.Status != "completed" || asked != 1 || len(calls) != 3 || len(calls[0].body["nodes"].([]any)) != 500 || len(calls[2].body["nodes"].([]any)) != 234 {
		t.Fatalf("%d asked, %d calls, %+v", asked, len(calls), out)
	}
	read := out.Cells[3]
	if read.Path != "source" || read.CalledBy != "main" || read.Batches != 3 || read.Rows != 1234 || out.Cells[4].Path != "main" {
		t.Fatalf("%+v", out.Cells)
	}

	// A refusal stops the reading, and the program tells how far it came.
	api.refuse = `"id":501`
	out = run(n)
	if len(api.take()) != 2 || !strings.Contains(out.Error, "stopped after 500 rows") {
		t.Fatalf("%+v", out)
	}
	api.refuse = ""

	early := saveNote(t, env, "early", source, programCell("def run(ctx):\n  for rows in ctx.batches('source', size=10, data={'dry_run': False}):\n    return rows", false, "source"))
	out = run(early)
	if out.Status != "completed" || out.Cells[0].Rows != 10 || out.Cells[1].Rows != 10 {
		t.Fatalf("%+v", out)
	}
	source.SQL, source.Template = "SELECT nope FROM customers", false
	out = run(saveNote(t, env, "broken", source, programCell("def run(ctx):\n  for rows in ctx.batches('source'):\n    pass", false, "source")))
	if out.Status != "failed" || !strings.Contains(out.Error, "nope") {
		t.Fatalf("%+v", out)
	}
	env.srv.local.SetDefaults(store.Limits{MaxOpen: 1}, time.Minute)
	if out := run(early); out.Status != "failed" || !strings.Contains(out.Error, "more connections") {
		t.Fatalf("%+v", out)
	}
}

func TestNotebookRunWithoutLimit(t *testing.T) {
	env := newMCPEnv(t, "")
	if d := env.srv.notebookCfg().MaxDuration; d != 30*time.Minute {
		t.Fatal("default", d)
	}
	env.srv.useSettings(applySettings(&env.srv.base, map[string]json.RawMessage{"notebook.max_duration": json.RawMessage("0")}), false)
	if d := env.srv.notebookCfg().MaxDuration; d != 0 {
		t.Fatal("zero was replaced", d)
	}
	n := saveNote(t, env, "nolimit", notebook.Cell{Path: "a", ConnectionID: mustConnection(t, env.st, env.alice, "shop").ID, SQL: "SELECT 1"})
	runNote(t, env, n, notebookRunRequest{}, 200)
}

func TestNotebookRunAllowsWritesUpFront(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop")
	target := addAPI(t, env, "api", api.URL, func(c *store.Connection) { c.Production = true })
	source := notebook.Cell{Path: "source", Manual: true, ConnectionID: shop.ID, SQL: "SELECT id, name FROM customers"}
	push := notebook.Cell{Path: "push", Manual: true, Write: true, Sink: givenSink(target)}
	n := saveNote(t, env, "unasked", source, push, programCell(guideProgram, false, "source", "push"))

	// Nobody answers a question here, so the run ends only if none is asked.
	if out := runNote(t, env, n, notebookRunRequest{AllowWrites: true}, 200); out.Status != "completed" || len(api.take()) == 0 {
		t.Fatalf("%+v", out)
	}
	runNote(t, env, n, notebookRunRequest{Background: true}, 403)
	runNote(t, env, n, notebookRunRequest{Background: true, AllowWrites: true}, 202)

	// Emptying a table is covered too, by a statement and by a transfer.
	pass := notebook.Cell{Path: "pass", Write: true, ConnectionID: shop.ID, SQL: "UPDATE customers SET name = name"}
	files := t.TempDir()
	for _, name := range []string{"shop.db", "other.db"} {
		db, err := sql.Open("sqlite", filepath.Join(files, name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("CREATE TABLE customers (id INTEGER, name TEXT); INSERT INTO customers VALUES (1, 'Ada'), (2, 'Bo')"); err != nil {
			t.Fatal(err)
		}
		_ = db.Close()
	}
	if err := engine.ConfigureFiles(files); err != nil {
		t.Fatal(err)
	}
	other := addAPI(t, env, "other", "", func(c *store.Connection) { c.DBType, c.Host, c.Database, c.Options = "sqlite", "", "other.db", nil })
	load := notebook.Cell{Path: "load", Write: true, ConnectionID: shop.ID, SQL: "SELECT id, name FROM customers",
		Transfer: &notebook.Transfer{ConnectionID: other, Table: "backup", Wipe: true, Batch: 100}}
	runNote(t, env, saveNote(t, env, "setup", notebook.Cell{Path: "make", Write: true, ConnectionID: other, SQL: "CREATE TABLE backup (id INTEGER, name TEXT); INSERT INTO backup VALUES (9, 'old')"}), notebookRunRequest{}, 200)
	wipe := saveNote(t, env, "wipe", pass, load)
	runNote(t, env, wipe, notebookRunRequest{}, 409)
	runNote(t, env, wipe, notebookRunRequest{AllowWrites: true}, 200)
	left := runNote(t, env, saveNote(t, env, "left", notebook.Cell{Path: "a", ConnectionID: other, SQL: "SELECT id FROM backup WHERE id = 9"}), notebookRunRequest{}, 200)
	if left.Cells[0].Rows != 0 {
		t.Fatalf("%+v", left)
	}

	// A schedule needs its own permission, which leaves production out.
	prod := saveNote(t, env, "wipe-prod", notebook.Cell{Path: "pass", Write: true, ConnectionID: mustConnection(t, env.st, env.alice, "shop-prod").ID, SQL: pass.SQL})
	for _, c := range []struct {
		note  store.Notebook
		allow bool
		ok    bool
	}{{wipe, false, false}, {wipe, true, true}, {prod, true, false}} {
		w := scheduleHTTP(t, env, env.alice, "POST", "", notebookScheduleRequest{NotebookID: c.note.ID, Name: "s", CronSpec: "@hourly", AllowEveryRow: c.allow}, env.srv.saveNotebookSchedule)
		var v store.NotebookSchedule
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.AllowEveryRow != c.allow {
			t.Fatal(w.Body.String())
		}
		saved, _ := env.st.GetNotebookSchedule(context.Background(), v.ID)
		_, err := env.srv.beginScheduledRun(context.Background(), saved)
		if (err == nil) != c.ok {
			t.Fatal(c, err)
		}
	}
}

func TestAgentEmailNeedsSomeoneToAsk(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	n := saveNote(t, env, "mail", programCell("def run(ctx):\n  pass", true))
	for _, preview := range []bool{false, true} {
		_, _, err := env.srv.beginNotebookRun(context.Background(), env.alice, &n, n.Document, n.Version, notebookRunRequest{Preview: preview}, runPolicy{source: "mcp"})
		if (err == nil) != preview {
			t.Fatal(preview, err)
		}
	}
}

func TestFailedProgramHasResultList(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	out := runNote(t, env, saveNote(t, env, "fails", programCell("def run(ctx):\n  fail('x')", false)), notebookRunRequest{}, 422)
	if r := out.Cells[0].Result; r == nil || r.Results == nil {
		t.Fatalf("the workspace reads a list: %+v", r)
	}
}

func TestProgramReadsKeptAnswer(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	items := strings.Repeat(`{"id":"node","status":"created"},`, 20000)
	answer := `{"payload":{"nodes":{"created":9007199254740993,"terminated":2},"items":[` + strings.TrimSuffix(items, ",") + `]}}`
	status := http.StatusOK
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer api.Close()
	target := addAPI(t, env, "api", api.URL, nil)
	sink := givenSink(target)
	sink.Answer = []string{"payload.nodes", "payload.nodes.created", "payload.missing"}
	push := notebook.Cell{Path: "push", Manual: true, Write: true, Sink: sink}
	n := saveNote(t, env, "kept", push, programCell(`def run(ctx):
    res = ctx.run("push", rows=[{"id": 1}])
    return [{"ok": res.ok, "text": res.rows[0]["response"], "created": json.decode(res.rows[0]["response"])["payload"]["nodes"]["created"] if res.ok else 0}]`, false, "push"))
	row := func(out notebookResult) []any { return out.Cells[len(out.Cells)-1].Result.Results[0].Rows[0] }
	out := runNote(t, env, n, notebookRunRequest{}, 200)
	if r := row(out); r[2] != `{"payload":{"nodes":{"created":9007199254740993,"terminated":2}}}` {
		t.Fatalf("%+v", r)
	}

	// A refusal keeps the API's own text, cut as before.
	status = http.StatusUnprocessableEntity
	out = runNote(t, env, n, notebookRunRequest{}, 200)
	if r := row(out); r[1] != false || !strings.HasPrefix(r[2].(string), `{"payload"`) || len(r[2].(string)) != maxSinkAnswer+len("…") {
		t.Fatalf("%+v", r[1])
	}

	// So does an answer that is not JSON; the rows were taken.
	status, answer = http.StatusOK, "done"
	n.Document.Cells[1].Program.Code = "def run(ctx):\n  res = ctx.run('push', rows=[{'id': 1}])\n  return [{'ok': res.ok, 'text': res.rows[0]['response']}]"
	if err := env.st.SaveNotebook(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	if r := row(runNote(t, env, n, notebookRunRequest{}, 200)); r[0] != true || r[1] != "done" {
		t.Fatalf("%+v", r)
	}
}

func TestProgramBatchesByGroup(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	for name, c := range map[string]struct{ groups, args, want, err string }{
		"whole groups": {"a a b b b c d d", "size=4, group_by='g'", "aa|bbbc|dd", ""},
		"full group":   {"a a a b b b", "size=3, group_by='g'", "aaa|bbb", ""},
		"last row":     {"a a b", "size=2, group_by='g'", "aa|b", ""},
		"one each":     {"a b c", "size=1, group_by='g'", "a|b|c", ""},
		"no group":     {"a a b b b c", "size=4", "aabb|bc", ""},
		"too large":    {"a b b b", "size=2, group_by='g'", "", "more rows than the size of 2"},
		"not ordered":  {"a b a", "size=2, group_by='g'", "", "order the query by g"},
		"no column":    {"a", "group_by='x'", "", "group column not found: x"},
	} {
		sql := "SELECT '" + strings.ReplaceAll(c.groups, " ", "' AS g UNION ALL SELECT '") + "' AS g"
		n := saveNote(t, env, strings.ReplaceAll(name, " ", "-"), notebook.Cell{Path: "source", Manual: true, ConnectionID: shop, SQL: sql},
			programCell("def run(ctx):\n  return [{'got': '|'.join([''.join([r['g'] for r in rows]) for rows in ctx.batches('source', "+c.args+")])}]", false, "source"))
		if c.err != "" {
			if out := runNote(t, env, n, notebookRunRequest{}, 422); !strings.Contains(out.Error, c.err) {
				t.Errorf("%s: %s", name, out.Error)
			}
			continue
		}
		out := runNote(t, env, n, notebookRunRequest{}, 200)
		if got := out.Cells[len(out.Cells)-1].Result.Results[0].Rows[0][0]; got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}
