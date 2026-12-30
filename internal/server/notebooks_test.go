package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func notebookHTTP(t *testing.T, env *mcpEnv, user *store.User, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, user))
	w := httptest.NewRecorder()
	return callNotebookRoute(env.srv, w, r, path)
}

// privateNotebooks lets owners keep notebooks to themselves, as before
// notebooks were shared with everyone by default.
func privateNotebooks(t *testing.T, env *mcpEnv) {
	t.Helper()
	if err := env.st.SetSetting(context.Background(), notebookAccessSetting, `{"allow_private":true}`); err != nil {
		t.Fatal(err)
	}
}

// unshare takes a notebook's sharing list away, which a new one starts
// with as shared with everyone.
func unshare(t *testing.T, env *mcpEnv, id string) {
	t.Helper()
	if err := env.st.SetNotebookAccess(context.Background(), id, nil); err != nil {
		t.Fatal(err)
	}
}

func callNotebookRoute(s *Server, w *httptest.ResponseRecorder, r *http.Request, path string) *httptest.ResponseRecorder {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) > 1 {
		r.SetPathValue("note", parts[1])
	}
	switch {
	case path == "/notebooks":
		s.saveNotebook(w, r)
	case strings.HasSuffix(path, "/run"):
		s.runNotebook(w, r)
	case strings.HasSuffix(path, "/publish"):
		s.publishNotebook(w, r)
	default:
		s.getNotebook(w, r)
	}
	return w
}

func TestNotebookExecutionAndPublishing(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, err := env.st.ListGrants(ctx, env.alice)
	if err != nil {
		t.Fatal(err)
	}
	var shop, prod string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
		if g.Connection.Name == "shop-prod" {
			prod = g.Connection.ID
		}
	}
	doc := notebook.Document{Cells: []notebook.Cell{
		{ID: "b", Path: "result", ConnectionID: shop, SQL: `SELECT name FROM customers WHERE id = {{ param (index .cells.seed 0).id }}`, Enabled: true, Output: true, Template: true, Dependencies: []string{"seed"}},
		{ID: "a", Path: "seed", ConnectionID: shop, SQL: `SELECT {{ param .data.id }} AS id`, Enabled: true, Output: false, Template: true},
	}, Parameters: []notebook.Parameter{{Name: "id", Type: "number", Required: true}}}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "Report", Path: "report", Document: doc})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var n store.Notebook
	if err := json.Unmarshal(w.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	privateNotebooks(t, env)
	unshare(t, env, n.ID)
	w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Data: map[string]any{"id": 1.0}})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var out notebookResult
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Cells) != 2 || out.Cells[0].Path != "seed" || out.Cells[0].Result != nil || out.Cells[1].Result.Results[0].Rows[0][0] != "Ada" {
		t.Fatalf("%s", w.Body.String())
	}
	history, err := env.st.GetNotebookRun(ctx, out.ID)
	if err != nil || strings.Contains(string(history.Info), "Ada") || strings.Contains(string(history.Info), "SELECT") {
		t.Fatalf("%s %v", history.Info, err)
	}
	w = notebookHTTP(t, env, env.bob, "GET", "/notebooks/"+n.ID, nil)
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}
	raw, hash, _ := auth.NewAccessToken()
	token := &store.AccessToken{UserID: env.alice.ID, TokenHash: hash, Name: "endpoint", ReadOnly: true, ConnectionID: shop}
	if err := env.st.CreateAccessToken(ctx, token); err != nil {
		t.Fatal(err)
	}
	request := func(method, url, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, url, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)
		return w
	}
	w = request("GET", "/api/v1/run/report?id=1", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Ada") {
		t.Fatal(w.Code, w.Body.String())
	}
	n.Document.Cells[0].SQL = "SELECT 'draft'"
	if err := env.st.SaveNotebook(ctx, &n); err != nil {
		t.Fatal(err)
	}
	// The SQL shown to a caller is part of the execution contract. A stale
	// client must not silently run a newer saved draft.
	w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version - 1, Data: map[string]any{"id": 1.0}})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "reload before running") {
		t.Fatal(w.Code, w.Body.String())
	}
	w = request("POST", "/api/v1/run/report", `{"id":1}`)
	if w.Code != 200 || strings.Contains(w.Body.String(), "draft") {
		t.Fatal(w.Code, w.Body.String())
	}
	n.Document = notebook.Document{Cells: []notebook.Cell{{ID: "write", Path: "write", ConnectionID: prod, SQL: "UPDATE customers SET name='changed' WHERE id=1", Enabled: true, Write: true, Output: true}}}
	if err := env.st.SaveNotebook(ctx, &n); err != nil {
		t.Fatal(err)
	}
	w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version})
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Preview: true})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if len(out.Cells) != 1 || out.Cells[0].Confirmation == "" {
		t.Fatal(w.Body.String())
	}
	w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Confirmations: map[string]string{"write": out.Cells[0].Confirmation}})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}
	w = request("POST", "/api/v1/run/report", `{}`)
	if w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := env.st.DeleteAccessToken(ctx, env.alice.ID, token.ID); err != nil {
		t.Fatal(err)
	}
	w = request("GET", "/api/v1/run/report", "")
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestNotebookSharingDoesNotGrantDatabaseAccess(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var id string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			id = g.Connection.ID
		}
	}
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "private db", Path: "private-db", Document: notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "a", ConnectionID: id, SQL: "select 1", Enabled: true}}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetNotebookAccess(ctx, n.ID, []store.NotebookAccess{{SubjectType: "user", SubjectID: env.bob.ID, Permission: "run"}}); err != nil {
		t.Fatal(err)
	}
	w := notebookHTTP(t, env, env.bob, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version})
	if w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
	w = notebookHTTP(t, env, env.bob, "POST", "/notebooks/"+n.ID+"/publish", map[string]any{"version": 1, "publish": true})
	if w.Code != 403 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestNotebookBackgroundCancellation(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var id string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			id = g.Connection.ID
		}
	}
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Long read", Path: "long-read", Document: notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "a", ConnectionID: id, SQL: `WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x<1000000000) SELECT sum(x) FROM n`, Enabled: true}}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Background: true})
	if w.Code != http.StatusAccepted {
		t.Fatal(w.Code, w.Body.String())
	}
	var run store.NotebookRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	// Simulate cancellation handled by a different replica: it only updates
	// the shared store, with no access to this worker's in-memory engine.
	if err := env.st.CancelNotebookRun(ctx, run.ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(4 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("background worker did not acknowledge cancellation")
		case <-tick.C:
			state, err := env.st.GetNotebookRun(ctx, run.ID)
			if err != nil {
				t.Fatal(err)
			}
			if state.Status != "running" {
				if state.Status != "cancelled" {
					t.Fatalf("%+v", state)
				}
				return
			}
		}
	}
}

func TestNotebookEndpointBasePathAndTokenScope(t *testing.T) {
	env := newMCPEnv(t, "/dataport")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var shop, prod string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
		if g.Connection.Name == "shop-prod" {
			prod = g.Connection.ID
		}
	}
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Read", Path: "read", Document: notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "a", ConnectionID: shop, SQL: "SELECT 1", Enabled: true, Output: true}}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}
	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "scoped", TokenHash: hash, ConnectionID: prod}); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/dataport/api/v1/run/read/a", nil)
	r.Header.Set("Authorization", "Bearer "+raw)
	w := httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatal(w.Code, w.Body.String())
	}
	r = httptest.NewRequest("GET", "/dataport/api/v1/run/read/a", nil)
	w = httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestNotebookNullCollectionsAndMetadata(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var id string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			id = g.Connection.ID
		}
	}
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Minimal API notebook", Path: "minimal", Document: notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "a", ConnectionID: id, SQL: "SELECT 1", Enabled: true}}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetNotebookAccess(ctx, n.ID, []store.NotebookAccess{{SubjectType: "user", SubjectID: env.bob.ID, Permission: "run"}}); err != nil {
		t.Fatal(err)
	}
	w := notebookHTTP(t, env, env.bob, "GET", "/notebooks/"+n.ID, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"dependencies":[]`) || !strings.Contains(w.Body.String(), `"parameters":[]`) {
		t.Fatal(w.Code, w.Body.String())
	}
	meta := notebookRunMetadata(notebookResult{Error: "invalid input: secret", Cells: []notebookCellResult{{Path: "a", Error: "invalid input: secret", SQL: "secret", Args: []any{"secret"}}}})
	b, _ := json.Marshal(meta)
	if strings.Contains(string(b), "secret") {
		t.Fatal("sensitive error leaked to run history", string(b))
	}
}

func TestNotebookConfirmationBindsValues(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var shop, prod string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
		if g.Connection.Name == "shop-prod" {
			prod = g.Connection.ID
		}
	}
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Confirm", Path: "confirm-values", Document: notebook.Document{Parameters: []notebook.Parameter{{Name: "id", Type: "number", Required: true}, {Name: "name", Type: "string", Required: true}}, Cells: []notebook.Cell{
		{ID: "seed", Path: "seed", ConnectionID: shop, SQL: `SELECT {{ param .data.id }} AS id`, Template: true, Enabled: true},
		{ID: "write", Path: "write", ConnectionID: prod, SQL: `UPDATE customers SET name = {{ param .data.name }} WHERE id = {{ param (index .cells.seed 0).id }}`, Template: true, Write: true, Enabled: true, Dependencies: []string{"seed"}},
	}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	data := map[string]any{"id": 1.0, "name": "approved"}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Preview: true, Data: data})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	var preview notebookResult
	if err := json.Unmarshal(w.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	confirmation := map[string]string{"write": preview.Cells[1].Confirmation}
	for _, changed := range []map[string]any{{"id": 2.0, "name": "approved"}, {"id": 1.0, "name": "not-approved"}} {
		w = notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version, Data: changed, Confirmations: confirmation})
		if w.Code != 409 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	g, pw, err := env.srv.resolveGrant(ctx, env.alice, shop)
	if err != nil {
		t.Fatal(err)
	}
	result, err := env.srv.execute(ctx, env.alice, g, pw, execInput{SQL: "SELECT name FROM customers WHERE id=1", ReadOnly: true, Source: "notebook"})
	if err != nil || result.Results[0].Rows[0][0] != "Ada" {
		t.Fatal("unapproved write ran", result, err)
	}
}

func TestNotebookPrecheckMatchesCellChecks(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var shop, prod string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
		if g.Connection.Name == "shop-prod" {
			prod = g.Connection.ID
		}
	}
	// A caller nobody can ask is refused a production transfer target before
	// any cell commits.
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Transfer", Path: "transfer", Document: notebook.Document{Cells: []notebook.Cell{
		{ID: "w", Path: "w", ConnectionID: shop, SQL: "UPDATE customers SET name = 'changed' WHERE id = 1", Enabled: true, Write: true},
		{ID: "t", Path: "t", ConnectionID: shop, SQL: "SELECT id, name FROM customers", Enabled: true, Write: true, Transfer: &notebook.Transfer{ConnectionID: prod, Table: "customers", Batch: 10}},
	}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.srv.beginNotebookRun(ctx, env.alice, n, n.Document, n.Version, notebookRunRequest{}, runPolicy{noProductionWrites: true, source: "endpoint"}); err == nil {
		t.Fatal("unconfirmed production transfer accepted")
	}
	g, pw, err := env.srv.resolveGrant(ctx, env.alice, shop)
	if err != nil {
		t.Fatal(err)
	}
	result, err := env.srv.execute(ctx, env.alice, g, pw, execInput{SQL: "SELECT name FROM customers WHERE id=1", ReadOnly: true, Source: "notebook"})
	if err != nil || result.Results[0].Rows[0][0] != "Ada" {
		t.Fatal("earlier cell ran before the refusal", result, err)
	}
	// A transfer only reads its source, so a production source needs no
	// confirmation, before the run or when the cell runs.
	transfer := notebook.Cell{ID: "t", Path: "t", ConnectionID: prod, SQL: "SELECT 1", Enabled: true, Write: true, Transfer: &notebook.Transfer{ConnectionID: shop, Table: "customers", Batch: 10}}
	access, err := env.srv.cellAccess(ctx, env.alice, transfer, runPolicy{noProductionWrites: true}, false)
	if err != nil || needsConfirmation(transfer, access) {
		t.Fatal("transfer from production treated as a production write", err)
	}
	write := notebook.Cell{ID: "w", Path: "w", ConnectionID: prod, SQL: "DELETE FROM customers", Enabled: true, Write: true}
	if _, err := env.srv.cellAccess(ctx, env.alice, write, runPolicy{noProductionWrites: true}, false); err == nil {
		t.Fatal("unconfirmed production write accepted")
	}
}

func TestNotebookSharingDeduplicates(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Shared", Path: "shared", Document: notebook.Document{Cells: []notebook.Cell{}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	err := env.srv.setNotebookAccess(ctx, n, []store.NotebookAccess{
		{SubjectType: store.SubjectUser, SubjectID: env.bob.ID, Permission: "view"},
		{SubjectType: store.SubjectUser, SubjectID: env.bob.ID, Permission: "edit"},
		{SubjectType: store.SubjectUser, SubjectID: env.bob.ID, Permission: "run"},
	})
	if err != nil {
		t.Fatal(err)
	}
	access, err := env.st.NotebookAccess(ctx, n.ID)
	if err != nil || len(access) != 1 || access[0].Permission != "edit" {
		t.Fatalf("%+v %v", access, err)
	}
}

// A published endpoint follows its user's agent policy like MCP does, and a
// template cell is checked once rendered: "write" lets an agent change data
// but not run DDL hidden in a template.
func TestNotebookEndpointFollowsAgentPolicy(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, _ := env.st.ListGrants(ctx, env.alice)
	var shop string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
	}

	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "endpoint", TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	request := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/run/"+path, strings.NewReader(`{}`))
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)
		return w
	}
	publish := func(path string, cell notebook.Cell) {
		t.Helper()
		n := &store.Notebook{OwnerID: env.alice.ID, Name: path, Path: path, Document: notebook.Document{Cells: []notebook.Cell{cell}}}
		if err := env.st.SaveNotebook(ctx, n); err != nil {
			t.Fatal(err)
		}
		if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
			t.Fatal(err)
		}
	}

	publish("update", notebook.Cell{ID: "u", Path: "u", ConnectionID: shop, SQL: "UPDATE customers SET name = name WHERE id = 1", Enabled: true, Write: true, Output: true})
	publish("ddl", notebook.Cell{ID: "d", Path: "d", ConnectionID: shop, SQL: "{{ if true }}DROP TABLE customers{{ end }}", Enabled: true, Write: true, Output: true, Template: true})

	// A user who lets agents only read.
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPRead}); err != nil {
		t.Fatal(err)
	}
	if w := request("update"); w.Code != http.StatusForbidden {
		t.Fatalf("write with a read policy: %d %s", w.Code, w.Body.String())
	}

	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPWrite}); err != nil {
		t.Fatal(err)
	}
	if w := request("update"); w.Code != http.StatusOK {
		t.Fatalf("write with a write policy: %d %s", w.Code, w.Body.String())
	}
	if w := request("ddl"); w.Code == http.StatusOK || !strings.Contains(w.Body.String(), "not the schema") {
		t.Fatalf("DDL in a template with a write policy: %d %s", w.Code, w.Body.String())
	}

	// The table is still there.
	g, _ := env.st.GetGrant(ctx, env.alice, shop)
	res, err := env.srv.engine.Execute(ctx, g.Connection, "", engine.ExecRequest{UserID: env.alice.ID, SQL: "SELECT COUNT(*) FROM customers", MaxRows: 1})
	if err != nil || res.FirstError() != "" {
		t.Fatalf("customers dropped: %v %s", err, res.FirstError())
	}
}

// An editor who may only read a database cannot add a write cell on it,
// which would later run with the write grant of whoever runs the notebook;
// write cells they leave as they were still save.
func TestNotebookEditorCannotAddWritesWhereReadOnly(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()

	ro := &store.Connection{Name: "shop-ro", DBType: "sqlite", Database: "shop.db", Access: []store.Access{
		{SubjectType: "user", SubjectID: env.alice.ID},
		{SubjectType: "user", SubjectID: env.bob.ID, ReadOnly: true},
	}}
	if err := env.st.CreateConnection(ctx, ro); err != nil {
		t.Fatal(err)
	}

	write := notebook.Cell{ID: "w", Path: "w", ConnectionID: ro.ID, SQL: "DELETE FROM customers WHERE id = 1", Enabled: true, Write: true}
	read := notebook.Cell{ID: "r", Path: "r", ConnectionID: ro.ID, SQL: "SELECT 1", Enabled: true, Output: true}

	n := &store.Notebook{OwnerID: env.alice.ID, Name: "shared", Path: "shared", Document: notebook.Document{Cells: []notebook.Cell{write, read}}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetNotebookAccess(ctx, n.ID, []store.NotebookAccess{{SubjectType: "user", SubjectID: env.bob.ID, Permission: "edit"}}); err != nil {
		t.Fatal(err)
	}

	save := func(cells ...notebook.Cell) error {
		existing, err := env.st.GetNotebook(ctx, env.bob, n.ID, false)
		if err != nil {
			t.Fatal(err)
		}
		_, err = env.srv.storeNotebook(ctx, env.bob, existing, saveNotebookRequest{Name: existing.Name, Path: existing.Path, Version: existing.Version, Document: notebook.Document{Cells: cells}})
		return err
	}

	// Changing the read cell keeps the write cell as it was: allowed.
	read.SQL = "SELECT 2"
	if err := save(write, read); err != nil {
		t.Fatalf("unchanged write cell: %v", err)
	}

	changed := write
	changed.SQL = "DELETE FROM customers"
	if err := save(changed, read); err == nil || !strings.Contains(err.Error(), "read-only for you") {
		t.Fatalf("changed write cell: %v", err)
	}

	added := notebook.Cell{ID: "x", Path: "x", ConnectionID: ro.ID, SQL: "UPDATE customers SET name = 'x' WHERE id = 1", Enabled: true, Write: true}
	if err := save(write, read, added); err == nil {
		t.Fatal("a read-only editor added a write cell")
	}

	// Turning a disabled write cell on is a change too.
	off := write
	off.Enabled = false
	n2 := &store.Notebook{OwnerID: env.alice.ID, Name: "off", Path: "off", Document: notebook.Document{Cells: []notebook.Cell{off, read}}}
	if err := env.st.SaveNotebook(ctx, n2); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetNotebookAccess(ctx, n2.ID, []store.NotebookAccess{{SubjectType: "user", SubjectID: env.bob.ID, Permission: "edit"}}); err != nil {
		t.Fatal(err)
	}
	n = n2
	if err := save(write, read); err == nil {
		t.Fatal("a read-only editor enabled a write cell")
	}

	// A template write cell renders from the cells it reads: changing what
	// one of them returns changes which rows it writes.
	seed := notebook.Cell{ID: "s", Path: "seed", ConnectionID: ro.ID, SQL: "SELECT 1 AS id", Enabled: true}
	tmpl := notebook.Cell{ID: "t", Path: "t", ConnectionID: ro.ID, SQL: "DELETE FROM customers WHERE id = {{ param (index .cells.seed 0).id }}",
		Enabled: true, Write: true, Template: true, Dependencies: []string{"seed"}}
	n3 := &store.Notebook{OwnerID: env.alice.ID, Name: "tmpl", Path: "tmpl", Document: notebook.Document{Cells: []notebook.Cell{seed, tmpl}}}
	if err := env.st.SaveNotebook(ctx, n3); err != nil {
		t.Fatal(err)
	}
	if err := env.st.SetNotebookAccess(ctx, n3.ID, []store.NotebookAccess{{SubjectType: "user", SubjectID: env.bob.ID, Permission: "edit"}}); err != nil {
		t.Fatal(err)
	}
	n = n3
	if err := save(seed, tmpl); err != nil {
		t.Fatalf("unchanged template and its input: %v", err)
	}
	seed.SQL = "SELECT id FROM customers"
	if err := save(seed, tmpl); err == nil {
		t.Fatal("a read-only editor changed the input of a template write cell")
	}
}

// Notebooks are shared work: a new one opens to every notebook user to
// edit, while running still needs the runner's own database access.
func TestNotebooksSharedByDefault(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	doc := notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "a", ConnectionID: shop, SQL: "SELECT 1", Enabled: true}}}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "Team", Path: "team", Document: doc})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var n store.Notebook
	_ = json.Unmarshal(w.Body.Bytes(), &n)

	got, err := env.st.GetNotebook(ctx, env.bob, n.ID, false)
	if err != nil || got.Permission != "edit" {
		t.Fatalf("bob cannot edit a shared notebook: %+v %v", got, err)
	}
	// Sharing still grants no database: bob has no grant on shop.
	if _, err := env.st.GetGrant(ctx, env.bob, shop); err == nil {
		t.Skip("bob has a grant on shop in this environment")
	}
	if w := notebookHTTP(t, env, env.bob, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version}); w.Code != http.StatusForbidden {
		t.Fatal(w.Code, w.Body.String())
	}

	// With private notebooks allowed the new one keeps its everyone share
	// until its owner narrows it.
	privateNotebooks(t, env)
	if got, err := env.st.GetNotebook(ctx, env.bob, n.ID, false); err != nil || got.Permission != "edit" {
		t.Fatalf("%+v %v", got, err)
	}
	unshare(t, env, n.ID)
	if _, err := env.st.GetNotebook(ctx, env.bob, n.ID, false); err == nil {
		t.Fatal("bob still sees a private notebook")
	}
	// Everyone is a valid share, without a subject id.
	if err := env.srv.setNotebookAccess(ctx, &n, []store.NotebookAccess{{SubjectType: store.SubjectEveryone, Permission: "run"}}); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.setNotebookAccess(ctx, &n, []store.NotebookAccess{{SubjectType: store.SubjectEveryone, SubjectID: "x", Permission: "run"}}); err == nil {
		t.Fatal("everyone with a subject id accepted")
	}
}

// The list of every run shows who ran which notebook, on which connection
// each cell ran and how many rows it read; while notebooks are shared work
// everyone sees everyone's runs, with private notebooks only their own.
func TestAllNotebookRuns(t *testing.T) {
	env := newMCPEnv(t, "")
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	doc := notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "list", ConnectionID: shop, SQL: "SELECT id FROM customers", Enabled: true}}}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "Team", Path: "team", Document: doc})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var n store.Notebook
	_ = json.Unmarshal(w.Body.Bytes(), &n)
	if w := notebookHTTP(t, env, env.alice, "POST", "/notebooks/"+n.ID+"/run", notebookRunRequest{Version: n.Version}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}

	list := func(u *store.User, query string) []store.NotebookRun {
		t.Helper()
		r := httptest.NewRequest("GET", "/notebook-runs"+query, nil)
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, u))
		w := httptest.NewRecorder()
		env.srv.allNotebookRuns(w, r)
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		var out struct {
			Items []store.NotebookRun `json:"items"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out.Items
	}
	runs := list(env.bob, "")
	if len(runs) != 1 || runs[0].Username != env.alice.Username || runs[0].NotebookName != "Team" || runs[0].Status != "completed" {
		t.Fatalf("%+v", runs)
	}
	var info notebookResult
	_ = json.Unmarshal(runs[0].Info, &info)
	if len(info.Cells) != 1 || info.Cells[0].Connection != "shop" || info.Cells[0].Rows != 2 || info.Cells[0].StartedAt == 0 {
		t.Fatalf("%s", runs[0].Info)
	}
	if strings.Contains(string(runs[0].Info), "SELECT") || strings.Contains(string(runs[0].Info), "Ada") {
		t.Fatalf("run history leaks SQL or rows: %s", runs[0].Info)
	}
	if len(list(env.bob, "?mine=1")) != 0 || len(list(env.alice, "?status=failed")) != 0 || len(list(env.alice, "?q=tea")) != 1 {
		t.Fatal("filters ignored")
	}
	if len(list(env.bob, "?user="+env.alice.Username[:2])) != 1 || len(list(env.bob, "?user=nobody")) != 0 {
		t.Fatal("user filter ignored")
	}
	future := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)
	if len(list(env.alice, "?from="+future)) != 0 || len(list(env.alice, "?to="+future)) != 1 {
		t.Fatal("time filter ignored")
	}

	privateNotebooks(t, env)
	if len(list(env.bob, "")) != 0 {
		t.Fatal("bob sees alice's runs with private notebooks")
	}
}

// QUERY sends its input in the body like POST and is read-only like GET.
func TestNotebookEndpointQueryMethod(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	n := &store.Notebook{OwnerID: env.alice.ID, Name: "Q", Path: "q", Document: notebook.Document{
		Cells: []notebook.Cell{
			{ID: "a", Path: "read", ConnectionID: shop, SQL: "SELECT name FROM customers WHERE id = {{ param .data.id }}", Template: true, Enabled: true, Output: true},
			{ID: "b", Path: "write", ConnectionID: shop, SQL: "UPDATE customers SET name = name WHERE id = 1", Write: true, Enabled: true},
		},
		Parameters: []notebook.Parameter{{Name: "id", Type: "number", Required: true}},
	}}
	if err := env.st.SaveNotebook(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
		t.Fatal(err)
	}
	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "q", TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	call := func(path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("QUERY", path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+raw)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)
		return w
	}
	w := call("/api/v1/run/q/read", `{"id": 1}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Ada") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := call("/api/v1/run/q", `{"id": 1}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "may only read") {
		t.Fatal("QUERY ran a write cell:", w.Code, w.Body.String())
	}
	if w := call("/api/v1/run/q/read", `not json`); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code, w.Body.String())
	}
}
