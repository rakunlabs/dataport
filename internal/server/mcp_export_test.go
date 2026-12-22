package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// dataport_export hands out a link that downloads every row once, past the
// MCP row cap; the link is checked again when it is opened.
func TestMCPExport(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	setExport := func(on bool, maxRows int) {
		env.srv.settingsMu.Lock()
		env.srv.cfg.MCP.ExportEnabled, env.srv.cfg.MCP.ExportMaxRows = on, maxRows
		env.srv.settingsMu.Unlock()
	}
	setExport(true, 0)

	// More rows than MCP returns per statement (50 here).
	res, err := env.srv.engine.Execute(ctx, shopConnection(t, env), "", engine.ExecRequest{
		SQL: "INSERT INTO customers WITH RECURSIVE n(i) AS (SELECT 3 UNION ALL SELECT i + 1 FROM n WHERE i < 120) SELECT i, 'c' || i FROM n",
	})
	if err != nil || res.FirstError() != "" {
		t.Fatal(err, res.FirstError())
	}

	exp := newExportClient(t, env)
	export, fetch, token := exp.export, exp.fetch, exp.token

	out, msg := export(map[string]any{"connection": "shop", "sql": "select id, name from customers order by id", "format": "csv", "filename": "../all customers"})
	if msg != "" {
		t.Fatal(msg)
	}

	if out.Filename != "all_customers.csv" || !strings.Contains(out.Command, "curl -sS --fail-with-body --compressed -o 'all_customers.csv.part'") ||
		!strings.HasPrefix(out.URL, env.httpSrv.URL+"/mcp/export/") {
		t.Fatalf("export: %+v", out)
	}

	code, hdr, body := fetch(out.URL)
	if code != http.StatusOK || hdr.Get("Content-Encoding") != "gzip" || !strings.Contains(hdr.Get("Content-Disposition"), "all_customers.csv") {
		t.Fatalf("download: %d %v %s", code, hdr, body)
	}

	lines := strings.Split(strings.TrimSpace(body), "\n")
	if len(lines) != 121 || lines[0] != "id,name" || lines[120] != "120,c120" {
		t.Fatalf("csv has %d lines: %q … %q", len(lines), lines[0], lines[len(lines)-1])
	}

	// A link opens once.
	if code, _, _ := fetch(out.URL); code != http.StatusGone {
		t.Fatalf("second download: %d", code)
	}

	// A HEAD, as link previews send, leaves the link unused.
	out, _ = export(map[string]any{"connection": "shop", "sql": "select 1 as one", "format": "csv"})

	if resp, err := http.Head(out.URL); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("head: %v %v", resp, err)
	}

	if code, _, body := fetch(out.URL); code != http.StatusOK || body != "one\n1\n" {
		t.Fatalf("download after a head: %d %q", code, body)
	}

	if code, _, _ := fetch(env.httpSrv.URL + "/mcp/export/made-up"); code != http.StatusGone {
		t.Fatalf("made-up link: %d", code)
	}

	// Tables, NDJSON, a row limit and a name in the wrong case.
	out, msg = export(map[string]any{"connection": "shop", "tables": []string{"CUSTOMERS"}, "format": "ndjson", "max_rows": 5})
	if msg != "" || out.Filename != "customers.ndjson" || out.MaxRows != 5 {
		t.Fatalf("table export: %s %+v", msg, out)
	}

	if _, _, body := fetch(out.URL); strings.Count(body, "\n") != 5 || !strings.HasPrefix(body, `{"id": 1, "name": "Ada"}`) {
		t.Fatalf("ndjson: %q", body)
	}

	// Several tables as SQL is one script.
	out, _ = export(map[string]any{"connection": "shop", "tables": []string{"customers", "orders"}, "format": "sql", "include_structure": true})
	if _, _, body := fetch(out.URL); !strings.Contains(body, "CREATE TABLE") || !strings.Contains(body, `INSERT INTO "main"."customers"`) {
		t.Fatalf("sql: %.300s", body)
	}

	// The server's cap wins over a larger ask.
	setExport(true, 3)

	out, _ = export(map[string]any{"connection": "shop", "sql": "select id from customers", "format": "json", "max_rows": 10})
	if _, _, body := fetch(out.URL); strings.Count(body, `"id"`) != 3 {
		t.Fatalf("capped json: %s", body)
	}

	setExport(true, 0)

	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"connection": "shop", "sql": "delete from customers", "format": "csv"}, "invalid export"},
		{map[string]any{"connection": "shop", "sql": "select 1; select 2", "format": "csv"}, "single reading statement"},
		{map[string]any{"connection": "shop", "sql": "select 1", "format": "sql"}, "sql is for tables"},
		{map[string]any{"connection": "shop", "format": "csv"}, "either sql or tables"},
		{map[string]any{"connection": "shop", "tables": []string{"nope"}, "format": "csv"}, "no table nope"},
		{map[string]any{"connection": "hidden", "sql": "select 1", "format": "csv"}, "unknown connection"},
	} {
		if _, msg := export(c.args); !strings.Contains(msg, c.want) {
			t.Errorf("%v: %q, want %q", c.args, msg, c.want)
		}
	}

	// Access checked again on download: a link made before the user turned
	// agents off for the connection, or before an admin turned exports
	// off, or before the token was revoked, does not open.
	out, _ = export(map[string]any{"connection": "shop", "sql": "select 1", "format": "csv"})

	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPOff}); err != nil {
		t.Fatal(err)
	}

	if code, _, body := fetch(out.URL); code != http.StatusForbidden || !strings.Contains(body, "not available to agents") {
		t.Fatalf("policy off: %d %s", code, body)
	}

	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPRead}); err != nil {
		t.Fatal(err)
	}

	out, _ = export(map[string]any{"connection": "shop", "sql": "select 1", "format": "csv"})
	setExport(false, 0)

	if code, _, _ := fetch(out.URL); code != http.StatusForbidden {
		t.Fatalf("exports off: %d", code)
	}

	setExport(true, 0)

	out, _ = export(map[string]any{"connection": "shop", "sql": "select 1", "format": "csv"})
	if err := env.st.DeleteAccessToken(ctx, env.alice.ID, token.ID); err != nil {
		t.Fatal(err)
	}

	if code, _, _ := fetch(out.URL); code != http.StatusForbidden {
		t.Fatalf("revoked token: %d", code)
	}
}

// exportClient calls dataport_export as alice with a read-only token and
// fetches its links without any credential, as curl would.
type exportClient struct {
	token  *store.AccessToken
	export func(args map[string]any) (exportOut, string)
	read   func(args map[string]any) (exportReadOut, string)
	fetch  func(link string) (int, http.Header, string)
}

func newExportClient(t *testing.T, env *mcpEnv) *exportClient {
	t.Helper()

	ctx := context.Background()

	raw, h, err := auth.NewAccessToken()
	if err != nil {
		t.Fatal(err)
	}

	token := &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: h, ReadOnly: true}
	if err := env.st.CreateAccessToken(ctx, token); err != nil {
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

	export := func(args map[string]any) (exportOut, string) {
		t.Helper()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_export", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}

		if res.IsError {
			return exportOut{}, res.Content[0].(*mcp.TextContent).Text
		}

		var out exportOut

		data, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(data, &out)

		return out, ""
	}

	read := func(args map[string]any) (exportReadOut, string) {
		t.Helper()

		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_export_read", Arguments: args})
		if err != nil {
			t.Fatal(err)
		}

		if res.IsError {
			return exportReadOut{}, res.Content[0].(*mcp.TextContent).Text
		}

		var out exportReadOut

		data, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(data, &out)

		return out, ""
	}

	// curl --compressed asks for gzip.
	fetch := func(link string) (int, http.Header, string) {
		t.Helper()

		req, _ := http.NewRequest(http.MethodGet, link, nil)
		req.Header.Set("Accept-Encoding", "gzip")

		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()

		var body io.Reader = resp.Body
		if resp.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			body = zr
		}

		b, _ := io.ReadAll(body)

		return resp.StatusCode, resp.Header, string(b)
	}

	return &exportClient{token: token, export: export, read: read, fetch: fetch}
}

func shopConnection(t *testing.T, env *mcpEnv) *store.Connection {
	t.Helper()

	conns, err := env.st.ListConnections(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range conns {
		if c.Name == "shop" {
			return c
		}
	}

	t.Fatal("no shop connection")

	return nil
}

// A MongoDB collection exports every document past the page limit, by a
// find or a pipeline, as NDJSON or CSV with Extended JSON values flattened.
// It runs against DATAPORT_TEST_MONGODB, as TestDocument.
func TestMCPExportDocuments(t *testing.T) {
	host, port := liveAddr(t, "DATAPORT_TEST_MONGODB")

	ctx := context.Background()
	env := newMCPEnv(t, "")
	env.srv.cfg.MCP.ExportEnabled = true

	pw, _ := env.srv.cipher.Encrypt(os.Getenv("DATAPORT_TEST_MONGODB_PASSWORD"))
	conn := &store.Connection{Name: "docs", DBType: "mongodb", Host: host, Port: port, Database: "dataport_export_test",
		Username: os.Getenv("DATAPORT_TEST_MONGODB_USER"), PasswordEnc: pw,
		Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
	if err := env.st.CreateConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}

	do := apiCaller(t, env)
	base := "/api/v1/connections/" + conn.ID + "/document/"
	q := "?database=dataport_export_test&collection=people"

	do("POST", base+"delete"+q, map[string]any{"filter": map[string]any{"_id": map[string]any{"$exists": true}}, "many": true})

	// More than a page of the document tools (1000).
	const total = 1500

	for start := 0; start < total; start += 500 {
		docs := make([]any, 0, 500)
		for i := start; i < start+500; i++ {
			docs = append(docs, map[string]any{"_id": i, "name": fmt.Sprintf("p%04d", i), "age": i % 90, "tags": []string{"a", "b"}})
		}

		if code, out := do("POST", base+"insert"+q, map[string]any{"documents": docs}); code != http.StatusOK {
			t.Fatalf("insert: %d %v", code, out)
		}
	}

	exp := newExportClient(t, env)

	out, msg := exp.export(map[string]any{"connection": "docs", "collection": "people", "format": "ndjson", "sort": map[string]any{"_id": 1}})
	if msg != "" || out.Filename != "people.ndjson" {
		t.Fatalf("export: %s %+v", msg, out)
	}

	code, _, body := exp.fetch(out.URL)
	lines := strings.Split(strings.TrimSpace(body), "\n")

	if code != http.StatusOK || len(lines) != total || !strings.Contains(lines[0], `"name":"p0000"`) {
		t.Fatalf("ndjson: %d, %d lines, first %q", code, len(lines), lines[0])
	}

	// A projection gives the CSV columns.
	out, _ = exp.export(map[string]any{"connection": "docs", "collection": "people", "format": "csv",
		"filter": map[string]any{"age": map[string]any{"$lt": 2}}, "projection": map[string]any{"name": 1, "tags": 1}, "sort": map[string]any{"_id": 1}})

	_, _, body = exp.fetch(out.URL)
	lines = strings.Split(strings.TrimSpace(body), "\n")

	if lines[0] != "_id,name,tags" || lines[1] != `0,p0000,"[""a"",""b""]"` || len(lines) != 1+2*((total+89)/90) {
		t.Fatalf("csv: %d lines %q", len(lines), lines[:2])
	}

	// A pipeline, with a row limit.
	out, msg = exp.export(map[string]any{"connection": "docs", "collection": "people", "format": "json", "max_rows": 3,
		"pipeline": []any{map[string]any{"$group": map[string]any{"_id": "$age", "n": map[string]any{"$sum": 1}}}, map[string]any{"$sort": map[string]any{"_id": 1}}}})
	if msg != "" {
		t.Fatal(msg)
	}

	var groups []map[string]any
	if _, _, body := exp.fetch(out.URL); json.Unmarshal([]byte(body), &groups) != nil || len(groups) != 3 || groups[0]["n"] != float64(17) {
		t.Fatalf("pipeline: %s", body)
	}

	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"connection": "docs", "collection": "people", "format": "csv", "pipeline": []any{map[string]any{"$out": "x"}}}, "cannot be exported"},
		{map[string]any{"connection": "docs", "collection": "people", "format": "sql"}, "runs no SQL"},
		{map[string]any{"connection": "docs", "sql": "select 1", "format": "csv"}, "runs no SQL"},
		{map[string]any{"connection": "docs", "format": "csv"}, "collection name is required"},
		{map[string]any{"connection": "docs", "statement": "SELECT * FROM people", "format": "csv"}, "runs no statements"},
	} {
		if _, msg := exp.export(c.args); !strings.Contains(msg, c.want) {
			t.Errorf("%v: %q, want %q", c.args, msg, c.want)
		}
	}
}

// A Redis database exports every key a pattern matches with its whole
// value, past the element limit of the key tools. It runs against
// DATAPORT_TEST_REDIS, as TestKeyValue.
func TestMCPExportKeys(t *testing.T) {
	host, port := liveAddr(t, "DATAPORT_TEST_REDIS")

	ctx := context.Background()
	env := newMCPEnv(t, "")
	env.srv.cfg.MCP.ExportEnabled = true

	pw, _ := env.srv.cipher.Encrypt(os.Getenv("DATAPORT_TEST_REDIS_PASSWORD"))
	conn := &store.Connection{Name: "cache", DBType: "redis", Host: host, Port: port, Database: "6", PasswordEnc: pw,
		Username: os.Getenv("DATAPORT_TEST_REDIS_USER"), Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
	if err := env.st.CreateConnection(ctx, conn); err != nil {
		t.Fatal(err)
	}

	do := apiCaller(t, env)
	path := "/api/v1/connections/" + conn.ID + "/kv/"

	do("POST", path+"command", map[string]any{"command": "FLUSHDB"})

	for i := range 300 {
		do("POST", path+"command", map[string]any{"command": fmt.Sprintf("SET user:%03d name%d", i, i)})
	}

	// A list longer than the key tools return (1000).
	big := make([]string, 1500)
	for i := range big {
		big[i] = strconv.Itoa(i)
	}

	if code, out := do("POST", path+"set", map[string]any{"key": "big", "type": "list", "value": big}); code != http.StatusOK {
		t.Fatalf("set: %d %v", code, out)
	}

	do("POST", path+"command", map[string]any{"command": "HSET profile:1 name ada lang go"})

	exp := newExportClient(t, env)

	out, msg := exp.export(map[string]any{"connection": "cache", "pattern": "user:*", "format": "ndjson"})
	if msg != "" || out.Filename != "keys.ndjson" {
		t.Fatalf("export: %s %+v", msg, out)
	}

	_, _, body := exp.fetch(out.URL)
	if lines := strings.Split(strings.TrimSpace(body), "\n"); len(lines) != 300 || !strings.Contains(lines[0], `"type":"string"`) {
		t.Fatalf("keys: %d lines, %q", len(lines), lines[0])
	}

	out, _ = exp.export(map[string]any{"connection": "cache", "pattern": "big", "format": "json"})

	var keys []datastore.KVValue
	if _, _, body := exp.fetch(out.URL); json.Unmarshal([]byte(body), &keys) != nil || len(keys) != 1 || len(keys[0].Value.([]any)) != 1500 || keys[0].Truncated {
		t.Fatalf("big list: %.200s", body)
	}

	out, _ = exp.export(map[string]any{"connection": "cache", "key_type": "hash", "format": "csv"})
	if _, _, body := exp.fetch(out.URL); body != "key,type,ttl,length,truncated,binary,value\nprofile:1,hash,-1,2,,,\"{\"\"lang\"\":\"\"go\"\",\"\"name\"\":\"\"ada\"\"}\"\n" {
		t.Fatalf("hash csv: %q", body)
	}

	if _, msg := exp.export(map[string]any{"connection": "cache", "key_type": "nope", "format": "csv"}); !strings.Contains(msg, "unknown key type") {
		t.Fatalf("bad type: %s", msg)
	}
}
