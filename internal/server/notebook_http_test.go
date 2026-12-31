package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

type apiCall struct {
	method, path, user, auth string
	body                     map[string]any
}

// fakeAPI records what it is sent; nodes answers the node list and refuse,
// when set, refuses the import holding that name.
type fakeAPI struct {
	*httptest.Server
	mu     sync.Mutex
	calls  []apiCall
	nodes  string
	refuse string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{nodes: `{"data":{"items":[{"id":"1"},{"id":"2"},{"id":"99","name":"gone"}]}}`}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		raw, _ := io.ReadAll(r.Body)
		c := apiCall{method: r.Method, path: r.URL.EscapedPath(), user: r.Header.Get("X-User"), auth: r.Header.Get("Authorization")}
		_ = json.Unmarshal(raw, &c.body)
		f.calls = append(f.calls, c)
		switch {
		case r.Method == http.MethodGet:
			_, _ = io.WriteString(w, f.nodes)
		case f.refuse != "" && strings.Contains(string(raw), f.refuse):
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":"validity overlaps"}`)
		default:
			_, _ = io.WriteString(w, `{"created":1}`)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPI) take() []apiCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func addAPI(t *testing.T, env *mcpEnv, name, url string, f func(*store.Connection)) string {
	t.Helper()
	enc, err := env.srv.cipher.Encrypt("tok")
	if err != nil {
		t.Fatal(err)
	}
	c := &store.Connection{Name: name, DBType: "http", Host: url, PasswordEnc: enc,
		Options: map[string]string{"allow": "POST /v1/*/import\nGET /v1/nodes\nPOST /v1/nodes/*/terminate"},
		Access:  []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
	if f != nil {
		f(c)
	}
	if err := env.st.CreateConnection(context.Background(), c); err != nil {
		t.Fatal(err)
	}
	return c.ID
}

func saveNote(t *testing.T, env *mcpEnv, path string, cells ...notebook.Cell) store.Notebook {
	t.Helper()
	for i := range cells {
		cells[i].ID, cells[i].Enabled, cells[i].Output = cells[i].Path, true, true
	}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: path, Path: path, Document: notebook.Document{
		Cells: cells, Parameters: []notebook.Parameter{{Name: "dry_run", Type: "boolean", Default: json.RawMessage("true")}},
	}})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var n store.Notebook
	_ = json.Unmarshal(w.Body.Bytes(), &n)
	return n
}

func runNote(t *testing.T, env *mcpEnv, n store.Notebook, req notebookRunRequest, code int) notebookResult {
	t.Helper()
	req.Version = n.Version
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", req)
	if w.Code != code {
		t.Fatal(w.Code, w.Body.String())
	}
	var out notebookResult
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func importSink(conn string) *notebook.Sink {
	return &notebook.Sink{ConnectionID: conn, Method: "POST", Path: "/v1/shop/import", Batch: 1,
		Headers: map[string]string{"X-User": "dataport:{{ .user }}"}, Body: `{"dry_run": {{ .data.dry_run }}, "nodes": {{ .rows | json }}}`}
}

func TestNotebookHTTPSink(t *testing.T) {
	env := newMCPEnv(t, "")
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	target := addAPI(t, env, "hierarchy", api.URL, nil)

	n := saveNote(t, env, "push", notebook.Cell{Path: "push", ConnectionID: shop, SQL: "SELECT id, name FROM customers ORDER BY id", Write: true, MaxRows: 1, Sink: importSink(target)})

	out := runNote(t, env, n, notebookRunRequest{Preview: true}, 200)
	if len(api.take()) != 0 || !strings.Contains(out.Cells[0].SQL, "requests: 2, rows: 2") || !strings.Contains(out.Cells[0].SQL, `"name":"Ada"`) {
		t.Fatalf("%+v", out)
	}

	out = runNote(t, env, n, notebookRunRequest{Data: map[string]any{"dry_run": false}}, 200)
	calls := api.take()
	if len(calls) != 2 || calls[0].path != "/v1/shop/import" || calls[0].user != "dataport:alice" || calls[0].auth != "Bearer tok" || calls[0].body["dry_run"] != false {
		t.Fatalf("%+v", calls)
	}
	if h := out.Cells[0].HTTP; h == nil || h.Requests != 2 || h.Rows != 2 || out.Cells[0].Rows != 2 || out.Cells[0].Result.Results[0].Rows[0][5] != `{"created":1}` {
		t.Fatalf("%+v", out.Cells[0])
	}
	run, err := env.st.GetNotebookRun(context.Background(), out.ID)
	if err != nil || !strings.Contains(string(run.Info), `"status":200`) || strings.Contains(string(run.Info), "Ada") || strings.Contains(string(run.Info), "created") {
		t.Fatal(string(run.Info), err)
	}

	// The first refusal stops, with the API's own message.
	api.refuse = "Ada"
	out = runNote(t, env, n, notebookRunRequest{}, 422)
	if len(api.take()) != 1 || !strings.Contains(out.Error, "validity overlaps") || !strings.Contains(out.Error, "422") {
		t.Fatalf("%+v", out)
	}
	n.Document.Cells[0].Sink.ContinueOnError = true
	if err := env.st.SaveNotebook(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	if out = runNote(t, env, n, notebookRunRequest{}, 422); len(api.take()) != 2 || out.Cells[0].HTTP.Failed != 1 {
		t.Fatalf("%+v", out)
	}

	// One path outside the list keeps every request from being sent.
	n.Document.Cells[0].Sink.Path = "/v1/{{ .row.id }}/{{ ternary \"import\" \"other\" (eq (toString .row.id) \"1\") }}"
	if err := env.st.SaveNotebook(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	if out = runNote(t, env, n, notebookRunRequest{}, 422); len(api.take()) != 0 || !strings.Contains(out.Error, "nothing was sent") {
		t.Fatalf("%+v", out)
	}
}

func TestNotebookHTTPSinkAccess(t *testing.T) {
	env := newMCPEnv(t, "")
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	prod := addAPI(t, env, "prod-api", api.URL, func(c *store.Connection) { c.Production = true })
	ro := addAPI(t, env, "ro-api", api.URL, func(c *store.Connection) { c.ReadOnly = true })

	cell := notebook.Cell{ID: "p", Path: "push", Enabled: true, ConnectionID: shop, SQL: "SELECT id FROM customers", Write: true}
	for name, conn := range map[string]string{"read-only": ro, "database": shop, "unknown": "nope"} {
		c := cell
		c.Sink = importSink(conn)
		w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "x", Path: "x", Document: notebook.Document{Cells: []notebook.Cell{c}}})
		if w.Code != http.StatusForbidden && w.Code != http.StatusBadRequest {
			t.Errorf("%s target saved: %d", name, w.Code)
		}
	}

	cell.Sink = importSink(prod)
	n := saveNote(t, env, "prod", cell)
	out := runNote(t, env, n, notebookRunRequest{}, 409)
	if len(api.take()) != 0 || !out.Cells[0].NeedsConfirmation || out.Cells[0].Confirmation == "" {
		t.Fatalf("%+v", out)
	}
	confirm := map[string]string{"push": out.Cells[0].Confirmation}
	// The confirmation is for these requests, not for others.
	runNote(t, env, n, notebookRunRequest{Confirmations: confirm, Data: map[string]any{"dry_run": false}}, 409)
	if len(api.take()) != 0 {
		t.Fatal("changed requests were sent")
	}
	runNote(t, env, n, notebookRunRequest{Confirmations: confirm}, 200)
	if len(api.take()) != 2 {
		t.Fatal("confirmed requests were not sent")
	}
}

func TestNotebookHTTPSync(t *testing.T) {
	env := newMCPEnv(t, "")
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	target := addAPI(t, env, "hierarchy", api.URL, nil)
	cells := func(sql string) []notebook.Cell {
		return []notebook.Cell{
			{Path: "source", ConnectionID: shop, SQL: sql},
			{Path: "service", ConnectionID: target, Request: &notebook.Request{Path: "/v1/nodes", Rows: "data.items"}},
			{Path: "extra", Compare: &notebook.Compare{Left: "service", Right: "source", Keys: []string{"id"}}},
			{Path: "terminate", Write: true, Sink: &notebook.Sink{ConnectionID: target, From: "extra", Method: "POST", Path: "/v1/nodes/{{ .row.id }}/terminate", Batch: 1}},
		}
	}
	runNote(t, env, saveNote(t, env, "sync", cells("SELECT id FROM customers")...), notebookRunRequest{}, 200)
	calls := api.take()
	if len(calls) != 2 || calls[1].path != "/v1/nodes/99/terminate" {
		t.Fatalf("%+v", calls)
	}

	// An empty source, or one cut by a row limit, must not terminate nodes.
	out := runNote(t, env, saveNote(t, env, "empty", cells("SELECT id FROM customers WHERE id < 0")...), notebookRunRequest{}, 422)
	if calls := api.take(); len(calls) != 1 || !strings.Contains(out.Error, "no rows") {
		t.Fatalf("%+v %+v", calls, out)
	}
	cut := cells("SELECT id FROM customers")
	cut[0].MaxRows = 1
	out = runNote(t, env, saveNote(t, env, "cut", cut...), notebookRunRequest{}, 422)
	if calls := api.take(); len(calls) != 1 || !strings.Contains(out.Error, "only part") {
		t.Fatalf("%+v %+v", calls, out)
	}
}

func waitRun(t *testing.T, env *mcpEnv, id string) *store.NotebookRun {
	t.Helper()
	for range 200 {
		run, err := env.st.GetNotebookRun(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != "running" {
			return run
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the run did not end")
	return nil
}

func TestScheduledHTTPSinkAsServiceUser(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	api := newFakeAPI(t)
	shopConn := mustConnection(t, env.st, env.alice, "shop")

	hook := make(chan failureNotice, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var f failureNotice
		_ = json.NewDecoder(r.Body).Decode(&f)
		hook <- f
	}))
	defer hookSrv.Close()

	admin := &store.User{Username: "root", PasswordHash: "x", Role: store.RoleAdmin}
	bot := &store.User{Username: "sync-bot", PasswordHash: "x", Role: store.RoleUser, Service: true}
	for _, u := range []*store.User{admin, bot} {
		if err := env.st.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if w := scheduleHTTP(t, env, admin, "PUT", "", map[string]any{"webhook_enabled": true, "webhook_url": hookSrv.URL}, env.srv.adminSetNotifications); w.Code != 200 || strings.Contains(w.Body.String(), "_enc") {
		t.Fatal(w.Code, w.Body.String())
	}

	access := []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}, {SubjectType: "user", SubjectID: bot.ID}}
	target := addAPI(t, env, "prod-api", api.URL, func(c *store.Connection) { c.Production, c.Access = true, access })
	shopConn.Access = access
	if err := env.st.UpdateConnection(ctx, shopConn); err != nil {
		t.Fatal(err)
	}
	n := saveNote(t, env, "nightly", notebook.Cell{Path: "push", ConnectionID: shopConn.ID, SQL: "SELECT id FROM customers", Write: true, Sink: importSink(target)})
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}

	req := notebookScheduleRequest{NotebookID: n.ID, Name: "nightly", CronSpec: "@hourly", Enabled: true, Published: true, RunAs: bot.ID, RunAsVersion: n.Version}
	if w := scheduleHTTP(t, env, env.alice, "POST", "", req, env.srv.saveNotebookSchedule); w.Code != http.StatusForbidden {
		t.Fatal("a user took the service user's access", w.Code)
	}
	w := scheduleHTTP(t, env, admin, "POST", "", req, env.srv.saveNotebookSchedule)
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var v notebookScheduleView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	start := func() (*store.NotebookRun, error) {
		saved, err := env.st.GetNotebookSchedule(ctx, v.ID)
		if err != nil {
			t.Fatal(err)
		}
		return env.srv.startScheduledRun(ctx, saved)
	}

	// Production is refused until the admin allows schedules on the target.
	if _, err := start(); err == nil || len(api.take()) != 0 {
		t.Fatal("a schedule wrote to production", err)
	}
	conn, _ := env.st.GetConnection(ctx, target)
	conn.Options["allow_scheduled"] = "true"
	if err := env.st.UpdateConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	run, err := start()
	if err != nil {
		t.Fatal(err)
	}
	if run = waitRun(t, env, run.ID); run.Status != "completed" || run.UserID != bot.ID {
		t.Fatalf("%+v %s", run, run.Info)
	}
	if calls := api.take(); len(calls) != 2 || calls[0].user != "dataport:sync-bot" {
		t.Fatalf("%+v", calls)
	}

	api.refuse = "nodes"
	if run, err = start(); err != nil {
		t.Fatal(err)
	}
	waitRun(t, env, run.ID)
	select {
	case f := <-hook:
		if f.Schedule.Name != "nightly" || f.RunAs != "sync-bot" || f.Run.Cells[0].HTTP.Failed != 1 || strings.Contains(f.body()+f.Run.Error+f.Run.Cells[0].Error, "overlaps") {
			t.Fatalf("%+v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no notification")
	}

	// A version published later does not get the service user's access.
	api.take()
	if err := env.st.SaveNotebook(ctx, &n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}
	if _, err := start(); err == nil || !strings.Contains(err.Error(), "approve") {
		t.Fatal("an unapproved version ran", err)
	}
	if len(api.take()) != 0 {
		t.Fatal("an unapproved version sent data")
	}
}

func TestServiceUserCannotSignIn(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	alice, _ := env.st.GetUserByUsername(ctx, "alice")
	bot := &store.User{Username: "bot", PasswordHash: alice.PasswordHash, Role: store.RoleUser, Service: true}
	if err := env.st.CreateUser(ctx, bot); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.srv.auth.Login(ctx, "alice", "x-password", "1", "", false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.srv.auth.Login(ctx, "bot", "x-password", "1", "", false); err == nil {
		t.Fatal("a service user signed in")
	}
}

func TestNotifyByNightmailAndSMTP(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	admin := &store.User{ID: "root", Username: "root", Role: store.RoleAdmin}

	type call struct {
		path, key, auth string
		body            map[string]any
	}
	var calls []call
	mailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := call{path: r.URL.Path, key: r.Header.Get("Idempotency-Key"), auth: r.Header.Get("Authorization")}
		_ = json.NewDecoder(r.Body).Decode(&c.body)
		calls = append(calls, c)
		// The first send fails once and is repeated with the same key.
		if len(calls) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"id":"file-1"}`)
	}))
	defer mailSrv.Close()

	set := func(body map[string]any) {
		t.Helper()
		if w := scheduleHTTP(t, env, admin, "PUT", "", body, env.srv.adminSetNotifications); w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	f := scheduleNotice(&store.NotebookSchedule{ID: "s", Name: "nightly", NotebookName: "Gece\r\nBcc: x@example.com", NotifyEmails: []string{"b@example.com"}},
		notebookResult{ID: "r", Status: "failed", Cells: []notebookCellResult{{Path: "push", Status: "failed"}}})

	set(map[string]any{"mail": "nightmail", "from": "Dataport <dp@example.com>", "to": []string{"a@example.com"}, "attach": true, "nightmail_url": mailSrv.URL, "nightmail_key": "nk"})
	if err := env.srv.notifyFailure(ctx, f); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || calls[0].path != "/v1/attachments" || calls[2].path != "/v1/emails/send" || calls[1].key != calls[2].key || calls[2].auth != "Bearer nk" {
		t.Fatalf("%+v", calls)
	}
	if report, _ := base64.StdEncoding.DecodeString(calls[0].body["content"].(string)); !strings.Contains(string(report), "push") {
		t.Fatal(string(report))
	}
	if len(calls[2].body["to"].([]any)) != 2 || calls[2].body["attachments"].([]any)[0] != "file-1" || strings.ContainsAny(calls[2].body["subject"].(string), "\r\n") {
		t.Fatalf("%+v", calls[2].body)
	}
	// Mail systems must not answer it, as over SMTP.
	if calls[2].body["autoSubmitted"] != "auto-generated" {
		t.Fatalf("%+v", calls[2].body)
	}
	// The saved key does not go to another server.
	if w := scheduleHTTP(t, env, admin, "PUT", "", map[string]any{"mail": "nightmail", "from": "dp@example.com", "nightmail_url": "https://evil.example.com"}, env.srv.adminSetNotifications); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code, w.Body.String())
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	got := make(chan string, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		var all strings.Builder
		in := bufio.NewReader(conn)
		data := false
		_, _ = io.WriteString(conn, "220 test\r\n")
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				return
			}
			all.WriteString(line)
			switch {
			case data && line == ".\r\n":
				data = false
				_, _ = io.WriteString(conn, "250 ok\r\n")
			case data:
			case strings.HasPrefix(line, "DATA"):
				data = true
				_, _ = io.WriteString(conn, "354 go\r\n")
			case strings.HasPrefix(line, "QUIT"):
				_, _ = io.WriteString(conn, "221 bye\r\n")
				got <- all.String()
				return
			default:
				_, _ = io.WriteString(conn, "250 ok\r\n")
			}
		}
	}()
	host, port, _ := net.SplitHostPort(l.Addr().String())
	p, _ := strconv.Atoi(port)
	set(map[string]any{"mail": "smtp", "from": "dp@example.com", "to": []string{"a@example.com"}, "attach": true, "smtp_host": host, "smtp_port": p, "smtp_tls": "none"})
	if err := env.srv.notifyFailure(ctx, f); err != nil {
		t.Fatal(err)
	}
	msg := <-got
	head, _, _ := strings.Cut(msg, "\r\n\r\n")
	if !strings.Contains(msg, "RCPT TO:<a@example.com>") || !strings.Contains(msg, "RCPT TO:<b@example.com>") || strings.Contains(head, "\r\nBcc:") || !strings.Contains(msg, `filename=run-r.txt`) {
		t.Fatal(msg)
	}
}

func TestHTTPSinkOverMCPAndEndpoint(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	api := newFakeAPI(t)
	addAPI(t, env, "api", api.URL, nil)
	addAPI(t, env, "prod-api", api.URL, func(c *store.Connection) { c.Production = true })

	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: env.httpSrv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{raw, http.DefaultTransport}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		return string(b), res.IsError
	}
	save := func(path, target string) {
		t.Helper()
		out, failed := call("dataport_save_notebook", map[string]any{"name": path, "path": path, "cells": []map[string]any{
			{"path": "rows", "connection": "shop", "sql": "SELECT id FROM customers"},
			{"path": "push", "sink": map[string]any{"connection": target, "from": "rows", "path": "/v1/shop/import", "body": "{{ .rows | json }}"}},
		}})
		if failed {
			t.Fatal(out)
		}
	}
	save("dev", "api")
	save("prod", "prod-api")

	if out, _ := call("dataport_get_notebook", map[string]any{"notebook": "dev"}); !strings.Contains(out, `"from":"rows"`) || !strings.Contains(out, `"batch":1000`) {
		t.Fatal(out)
	}
	if out, failed := call("dataport_run_notebook", map[string]any{"notebook": "dev"}); failed || len(api.take()) != 1 || !strings.Contains(out, `"requests":1`) {
		t.Fatal(out)
	}
	if out, failed := call("dataport_list_connections", nil); failed || !strings.Contains(out, "POST /v1/*/import") {
		t.Fatal(out)
	}
	if out, failed := call("dataport_notebook_guide", nil); failed || !strings.Contains(out, "ctx.batches") || !strings.Contains(out, "Programs are turned off") {
		t.Fatal(out)
	}
	// An agent writes the program of the guide and sees it run as a group.
	env.srv.cfg.Notebook.Programs = true
	cells := guideCells(t, "A large table to an API in batches", guideProgram)
	cells[0]["connection"], cells[1]["sink"].(map[string]any)["connection"] = "shop", "api"
	if out, failed := call("dataport_save_notebook", map[string]any{"name": "guide", "path": "guide", "cells": cells}); failed {
		t.Fatal(out)
	}
	if out, failed := call("dataport_run_notebook", map[string]any{"notebook": "guide", "preview": true}); failed || len(api.take()) != 0 || !strings.Contains(out, "/v1/items/import") {
		t.Fatal(out)
	}
	if out, failed := call("dataport_run_notebook", map[string]any{"notebook": "guide"}); failed || len(api.take()) != 1 || !strings.Contains(out, `"called_by":"main"`) || !strings.Contains(out, `"batches":1`) || !strings.Contains(out, `"rows":2`) {
		t.Fatal(out)
	}
	cells[2]["program"].(map[string]any)["code"] = "def run(ctx):\n  import os"
	if out, failed := call("dataport_save_notebook", map[string]any{"name": "bad", "path": "bad", "cells": cells}); !failed || !strings.Contains(out, "2:") {
		t.Fatal(out)
	}
	// The admin's permission for schedules does not reach agents.
	conn := mustConnection(t, env.st, env.alice, "prod-api")
	conn.Options["allow_scheduled"] = "true"
	if err := env.st.UpdateConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if out, failed := call("dataport_run_notebook", map[string]any{"notebook": "prod"}); !failed || len(api.take()) != 0 {
		t.Fatal(out)
	}
	// Agents that may only read cannot send.
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPRead}); err != nil {
		t.Fatal(err)
	}
	if out, failed := call("dataport_run_notebook", map[string]any{"notebook": "dev"}); !failed || len(api.take()) != 0 {
		t.Fatal(out)
	}

	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPDDL}); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"dev", "prod"} {
		n, err := env.st.GetNotebook(ctx, env.alice, path, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		method, path string
		code, sent   int
	}{{"GET", "dev", 403, 0}, {"POST", "dev", 200, 1}, {"POST", "prod", 403, 0}} {
		r := httptest.NewRequest(c.method, "/api/v1/run/"+c.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)
		if sent := len(api.take()); w.Code != c.code || sent != c.sent {
			t.Errorf("%s %s: %d, %d sent: %s", c.method, c.path, w.Code, sent, w.Body.String())
		}
	}
}

func TestNightmailRefusesAttachment(t *testing.T) {
	env := newMCPEnv(t, "")
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["attachments"] != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		if r.URL.Path == "/v1/emails/send" {
			sent++
		}
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}))
	defer srv.Close()
	key, _ := env.srv.cipher.Encrypt("k")
	cfg := notificationConfig{Mail: mailNightmail, From: "a@example.com", NightmailURL: srv.URL, NightmailKeyEnc: key, Attach: true}
	if err := env.srv.sendFailureMail(context.Background(), cfg, []string{"b@example.com"}, failureNotice{Text: "x"}); err != nil || sent != 1 {
		t.Fatal(err, sent)
	}
}

func TestHTTPSourcePages(t *testing.T) {
	env := newMCPEnv(t, "")
	// Seven items, three to a page, paged every way the cell knows.
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		from := 0
		num := func(k string) int { n, _ := strconv.Atoi(q.Get(k)); return n }
		switch r.URL.Path {
		case "/api/page":
			from = (num("page") - 1) * 3
		case "/api/offset", "/api/next", "/api/link", "/api/away":
			from = num("offset")
		case "/api/cursor":
			from = num("after")
		}
		items := []map[string]any{}
		for i := from; i < min(from+3, 7); i++ {
			item := map[string]any{"id": i}
			if i == 6 {
				item["late"] = true
			}
			items = append(items, item)
		}
		out := map[string]any{"items": items, "total": 7, "meta": map[string]any{}}
		if from+3 < 7 {
			next := srv.URL + r.URL.Path + "?offset=" + strconv.Itoa(from+3)
			switch r.URL.Path {
			case "/api/next":
				out["meta"] = map[string]any{"next": next}
			case "/api/away":
				out["meta"] = map[string]any{"next": "http://evil.example.com/api/away?offset=3"}
			case "/api/link":
				w.Header().Set("Link", `<`+srv.URL+`/api/link?offset=0>; rel="first", <?offset=`+strconv.Itoa(from+3)+`>; rel="next"`)
			case "/api/cursor":
				out["meta"] = map[string]any{"next": from + 3}
			case "/api/loop":
				out["meta"] = map[string]any{"next": 1}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()
	target := addAPI(t, env, "paged", srv.URL+"/api", func(c *store.Connection) { c.Options["allow"] = "GET /*" })

	for name, c := range map[string]struct {
		path   string
		paging *notebook.Paging
		total  string
		pages  int
		err    string
	}{
		"page":     {"/page?size=3&page=9", &notebook.Paging{Type: "page", Param: "page", Start: 1}, "total", 4, ""},
		"offset":   {"/offset", &notebook.Paging{Type: "offset", Param: "offset"}, "", 4, ""},
		"next":     {"/next", &notebook.Paging{Type: "next", Path: "meta.next"}, "total", 3, ""},
		"link":     {"/link", &notebook.Paging{Type: "link"}, "total", 3, ""},
		"cursor":   {"/cursor?size=3", &notebook.Paging{Type: "cursor", Path: "meta.next", Param: "after"}, "total", 3, ""},
		"one":      {"/next", nil, "total", 1, "7 rows but 3"},
		"ignored":  {"/plain", &notebook.Paging{Type: "page", Param: "page", Start: 1}, "", 2, "two pages are the same"},
		"loop":     {"/loop", &notebook.Paging{Type: "cursor", Path: "meta.next", Param: "after"}, "", 2, "already read"},
		"away":     {"/away", &notebook.Paging{Type: "next", Path: "meta.next"}, "", 1, "outside"},
		"typo":     {"/next", &notebook.Paging{Type: "next", Path: "mta.next"}, "", 1, "no place"},
		"no total": {"/next", nil, "count", 1, "no number"},
	} {
		n := saveNote(t, env, "p-"+strings.ReplaceAll(name, " ", "-"), notebook.Cell{Path: "list", ConnectionID: target, Request: &notebook.Request{Path: c.path, Rows: "items", Paging: c.paging, Total: c.total}})
		code := 200
		if c.err != "" {
			code = 422
		}
		out := runNote(t, env, n, notebookRunRequest{}, code)
		if h := out.Cells[0].HTTP; h == nil || h.Requests != c.pages || !strings.Contains(out.Error, c.err) {
			t.Errorf("%s: %+v %s", name, h, out.Error)
		}
		if c.err == "" {
			rs := out.Cells[0].Result.Results[0]
			if len(rs.Rows) != 7 || len(rs.Columns) != 2 || rs.Rows[0][1] != nil || rs.Rows[6][1] != true {
				t.Errorf("%s: %+v", name, rs)
			}
		}
	}
}

func TestNotebookCheckGuardsSink(t *testing.T) {
	env := newMCPEnv(t, "")
	api := newFakeAPI(t)
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	target := addAPI(t, env, "api", api.URL, nil)
	one, two := 1, 2
	cells := func(c notebook.Check) []notebook.Cell {
		c.From, c.Message = "rows", "too many to terminate"
		sink := importSink(target)
		sink.From = "guard"
		return []notebook.Cell{
			{Path: "rows", ConnectionID: shop, SQL: "SELECT id FROM customers"},
			{Path: "guard", Check: &c},
			{Path: "push", Write: true, Sink: sink},
		}
	}
	runNote(t, env, saveNote(t, env, "ok", cells(notebook.Check{Min: &one, Max: &two})...), notebookRunRequest{}, 200)
	if len(api.take()) != 2 {
		t.Fatal("the check did not pass its rows on")
	}
	// Running the sink alone still runs the check first.
	n := saveNote(t, env, "over", cells(notebook.Check{Max: &one})...)
	for _, req := range []notebookRunRequest{{}, {Cell: "push"}, {Preview: true}} {
		out := runNote(t, env, n, req, 422)
		if len(api.take()) != 0 || !strings.Contains(out.Error, "2 rows, more than 1: too many") {
			t.Fatalf("%+v", out)
		}
	}
	bad := cells(notebook.Check{})
	for i := range bad {
		bad[i].ID = bad[i].Path
	}
	if err := (notebook.Document{Cells: bad}).Validate(); err == nil {
		t.Fatal("a check without a limit was accepted")
	}
}
