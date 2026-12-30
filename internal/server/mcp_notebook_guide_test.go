package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// guideCells reads the cells of an example out of the guide, as an agent
// would copy them.
func guideCells(t *testing.T, title, code string) []map[string]any {
	t.Helper()
	_, text, ok := strings.Cut(notebookGuide, "## Example: "+title+"\n")
	if !ok {
		t.Fatal("no example", title)
	}
	text, _, _ = strings.Cut(text, "\n## ")
	quoted, _ := json.Marshal(code)
	var out []map[string]any
	for line := range strings.Lines(text) {
		if raw, ok := strings.CutPrefix(line, "- {"); ok {
			var cell map[string]any
			if err := json.Unmarshal([]byte("{"+strings.Replace(raw, "CODE", string(quoted), 1)), &cell); err != nil {
				t.Fatal(line, err)
			}
			out = append(out, cell)
		}
	}
	return out
}

// The examples of the guide work as they stand, once the connections are
// filled in.
func TestNotebookGuideExamples(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	ctx := context.Background()
	files := t.TempDir()
	open := func(name, ddl string) *sql.DB {
		d, err := sql.Open("sqlite", filepath.Join(files, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.Close() })
		if _, err := d.Exec(ddl); err != nil {
			t.Fatal(err)
		}
		return d
	}
	src := open("src.db", "CREATE TABLE customers (id INTEGER, name TEXT); INSERT INTO customers VALUES (1, ' a '), (2, 'b ')")
	dst := open("dst.db", "CREATE TABLE customers_copy (id INTEGER PRIMARY KEY, name TEXT)")
	if err := engine.ConfigureFiles(files); err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string]string{"SOURCE": "src.db", "TARGET": "dst.db"} {
		addAPI(t, env, name, "", func(c *store.Connection) {
			c.DBType, c.Host, c.Database, c.Options = "sqlite", "", file, map[string]string{}
		})
	}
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
	call := func(name string, args map[string]any) string {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_" + name, Arguments: args})
		if err != nil || res.IsError {
			t.Fatal(name, err, mustJSON(res))
		}
		return mustJSON(res)
	}
	copied := func(want string) {
		t.Helper()
		var got string
		if err := dst.QueryRow("SELECT group_concat(id || name, ',') FROM (SELECT * FROM customers_copy ORDER BY id)").Scan(&got); err != nil || got != want {
			t.Fatalf("%q %v", got, err)
		}
	}

	call("save_notebook", map[string]any{"name": "rows", "path": "rows", "cells": guideCells(t, "Rows into a table", guideTableProgram)})
	if out := call("run_notebook", map[string]any{"notebook": "rows", "preview": true}); !strings.Contains(out, "2 rows given") {
		t.Fatal(out)
	}
	call("run_notebook", map[string]any{"notebook": "rows"})
	copied("1a,2b")

	call("save_notebook", map[string]any{"name": "fresh", "path": "fresh", "cells": guideCells(t, "Only new rows", guideTableProgram)})
	for range 2 {
		call("run_notebook", map[string]any{"notebook": "fresh"})
		copied("1a,2b")
	}
	if _, err := src.Exec("INSERT INTO customers VALUES (3, ' c')"); err != nil {
		t.Fatal(err)
	}
	if out := call("run_notebook", map[string]any{"notebook": "fresh"}); !strings.Contains(out, `"rows":[[1]]`) {
		t.Fatal(out)
	}
	copied("1a,2b,3c")

	// Every tool the guide names is there.
	tools, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, tool := range tools.Tools {
		have[tool.Name] = true
	}
	for _, word := range strings.FieldsFunc(notebookGuide, func(r rune) bool { return r != '_' && (r < 'a' || r > 'z') }) {
		if strings.HasPrefix(word, "dataport_") && !have[word] {
			t.Error("the guide names a missing tool:", word)
		}
	}
}
