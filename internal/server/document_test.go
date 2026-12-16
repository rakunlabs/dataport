package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/rakunlabs/dataport/internal/store"
)

// A MongoDB connection is browsed and changed through the document routes
// and tools under the grants of the SQL ones: read-only grants are refused,
// production asks first, writes of many need a filter, and calls are
// logged. It runs against DATAPORT_TEST_MONGODB (host:port), with an
// account in DATAPORT_TEST_MONGODB_USER and _PASSWORD.
func TestDocument(t *testing.T) {
	host, port := liveAddr(t, "DATAPORT_TEST_MONGODB")

	ctx := context.Background()
	env := newMCPEnv(t, "")

	pw, _ := env.srv.cipher.Encrypt(os.Getenv("DATAPORT_TEST_MONGODB_PASSWORD"))
	conn := func(name string, set func(c *store.Connection)) *store.Connection {
		c := &store.Connection{Name: name, DBType: "mongodb", Host: host, Port: port, Database: "dataport_srv_test",
			Username: os.Getenv("DATAPORT_TEST_MONGODB_USER"), PasswordEnc: pw,
			Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
		if set != nil {
			set(c)
		}

		if err := env.st.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}

		return c
	}

	docs := conn("docs", nil)
	prod := conn("docs-prod", func(c *store.Connection) { c.Production = true })
	ro := conn("docs-ro", func(c *store.Connection) { c.ReadOnly = true })

	do := apiCaller(t, env)

	base := func(c *store.Connection, op string) string {
		return "/api/v1/connections/" + c.ID + "/document/" + op + "?database=dataport_srv_test&collection=people"
	}

	all := map[string]any{"_id": map[string]any{"$exists": true}}
	do("POST", base(docs, "delete"), map[string]any{"filter": all, "many": true})

	if code, out := do("POST", base(docs, "insert"), map[string]any{"documents": []any{
		map[string]any{"name": "ada", "age": 36}, map[string]any{"_id": "g", "name": "grace", "age": 85},
	}}); code != http.StatusOK || len(out["inserted_ids"].([]any)) != 2 {
		t.Fatalf("insert: %d %v", code, out)
	}

	if code, out := do("POST", base(docs, "find"), map[string]any{"filter": map[string]any{"age": map[string]any{"$gt": 40}}}); code != http.StatusOK ||
		len(out["documents"].([]any)) != 1 || out["next"] != "" {
		t.Fatalf("find: %d %v", code, out)
	}

	if code, out := do("GET", base(docs, "collection"), nil); code != http.StatusOK || out["documents"] != float64(2) {
		t.Fatalf("collection: %d %v", code, out)
	}

	if code, out := do("POST", base(docs, "count"), map[string]any{}); code != http.StatusOK || out["count"] != float64(2) {
		t.Fatalf("count: %d %v", code, out)
	}

	if code, out := do("POST", base(docs, "update"), map[string]any{"filter": map[string]any{}, "update": map[string]any{"$set": map[string]any{"x": 1}}, "many": true}); code != http.StatusBadRequest ||
		!strings.Contains(out["message"].(string), "give a filter") {
		t.Fatalf("update of every document without a filter: %d %v", code, out)
	}

	if code, out := do("POST", base(docs, "update"), map[string]any{"filter": map[string]any{"_id": "g"}, "replace": map[string]any{"name": "grace hopper"}}); code != http.StatusOK ||
		out["modified"] != float64(1) {
		t.Fatalf("replace: %d %v", code, out)
	}

	if code, _ := do("POST", base(ro, "insert"), map[string]any{"documents": []any{map[string]any{"a": 1}}}); code != http.StatusForbidden {
		t.Fatalf("insert on a read-only connection: %d", code)
	}

	out := []any{map[string]any{"$out": "copy"}}
	if code, _ := do("POST", base(ro, "aggregate"), map[string]any{"pipeline": out}); code != http.StatusForbidden {
		t.Fatalf("$out on a read-only connection: %d", code)
	}

	if code, res := do("POST", base(ro, "aggregate"), map[string]any{"pipeline": []any{map[string]any{"$match": map[string]any{}}}}); code != http.StatusOK ||
		len(res["documents"].([]any)) != 2 {
		t.Fatalf("read pipeline on a read-only connection: %d %v", code, res)
	}

	if code, res := do("POST", base(prod, "delete"), map[string]any{"filter": map[string]any{"_id": "g"}}); code != http.StatusConflict || res["confirmation_required"] != true {
		t.Fatalf("unconfirmed delete on production: %d %v", code, res)
	}

	if code, res := do("POST", base(prod, "delete"), map[string]any{"filter": map[string]any{"_id": "g"}, "confirm": true}); code != http.StatusOK || res["deleted"] != float64(1) {
		t.Fatalf("confirmed delete: %d %v", code, res)
	}

	if code, res := do("POST", "/api/v1/connections/"+docs.ID+"/query", map[string]any{"sql": "select 1"}); code != http.StatusBadRequest ||
		!strings.Contains(res["message"].(string), "does not run SQL") {
		t.Fatalf("sql on mongodb: %d %v", code, res)
	}

	if code, _ := do("POST", "/api/v1/connections/"+docs.ID+"/vector/scroll?collection=people", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("vector route on mongodb: %d", code)
	}

	logs, err := env.st.ListQueryLog(ctx, store.QueryLogFilter{ConnectionID: docs.ID})
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, l := range logs {
		seen[strings.Fields(l.SQL)[0]] = true
	}

	for _, op := range []string{"insert", "find", "count", "replace"} {
		if !seen[op] {
			t.Errorf("%s not logged: %v", op, seen)
		}
	}

	// Agents.
	call := mcpToolCaller(t, env)

	_, list := call("dataport_list_connections", nil)
	for _, c := range list["connections"].([]any) {
		m := c.(map[string]any)
		if m["name"] == "docs" && m["kind"] != "document" {
			t.Fatalf("kind: %v", m)
		}
	}

	if msg, res := call("dataport_document_find", map[string]any{"connection": "docs", "collection": "people", "filter": map[string]any{"name": "ada"}}); msg != "" ||
		len(res["documents"].([]any)) != 1 {
		t.Fatalf("find: %s %v", msg, res)
	}

	if msg, res := call("dataport_document_aggregate", map[string]any{"connection": "docs", "collection": "people",
		"pipeline": []any{map[string]any{"$count": "n"}}}); msg != "" || len(res["documents"].([]any)) != 1 {
		t.Fatalf("aggregate: %s %v", msg, res)
	}

	if msg, _ := call("dataport_document_find", map[string]any{"connection": "shop", "collection": "people"}); !strings.Contains(msg, "use dataport_query") {
		t.Fatalf("document tool on sql: %s", msg)
	}

	if msg, _ := call("dataport_query", map[string]any{"connection": "docs", "sql": "select 1"}); !strings.Contains(msg, "document_") {
		t.Fatalf("sql tool on mongodb: %s", msg)
	}

	if msg, res := call("dataport_document_insert", map[string]any{"connection": "docs", "collection": "people",
		"documents": []any{map[string]any{"name": "x"}}}); msg != "" || len(res["inserted_ids"].([]any)) != 1 {
		t.Fatalf("insert: %s %v", msg, res)
	}

	// Numbers an agent sends keep every digit and their type: the SDK's
	// own reading would make them float64.
	if msg, _ := call("dataport_document_insert", map[string]any{"connection": "docs", "collection": "people",
		"documents": []any{json.RawMessage(`{"_id": 9007199254740993, "whole": 10.0}`)}}); msg != "" {
		t.Fatalf("insert a big id: %s", msg)
	}

	if msg, res := call("dataport_document_find", map[string]any{"connection": "docs", "collection": "people",
		"filter": json.RawMessage(`{"_id": 9007199254740993}`)}); msg != "" || len(res["documents"].([]any)) != 1 {
		t.Fatalf("find by a big id: %s %v", msg, res)
	}

	// This client cannot ask the user, so production changes are refused.
	if msg, _ := call("dataport_document_delete", map[string]any{"connection": "docs-prod", "collection": "people",
		"filter": map[string]any{"name": "x"}}); !strings.Contains(msg, "confirmation") {
		t.Fatalf("delete on production: %s", msg)
	}
}

// A DynamoDB connection runs PartiQL statements: a SELECT reads on a
// read-only grant, other statements are writes; MongoDB runs none. It runs
// against DynamoDB Local at DATAPORT_TEST_DYNAMODB (host:port).
func TestDocumentStatement(t *testing.T) {
	host, port := liveAddr(t, "DATAPORT_TEST_DYNAMODB")

	ctx := context.Background()
	env := newMCPEnv(t, "")

	pw, _ := env.srv.cipher.Encrypt("local")
	conn := func(name string, ro bool) *store.Connection {
		c := &store.Connection{Name: name, DBType: "dynamodb", Host: host, Port: port, Database: "us-east-1", Username: "local", PasswordEnc: pw,
			ReadOnly: ro, Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
		if err := env.st.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}

		return c
	}

	rw, ro := conn("ddb", false), conn("ddb-ro", true)
	do := apiCaller(t, env)

	path := func(c *store.Connection) string { return "/api/v1/connections/" + c.ID + "/document/statement" }

	if code, out := do("POST", path(ro), map[string]any{"statement": `DELETE FROM "orders" WHERE "customer" = 'x' AND "id" = 1`}); code != http.StatusForbidden {
		t.Fatalf("a write statement on a read-only connection: %d %v", code, out)
	}

	if code, out := do("POST", path(rw), map[string]any{"statement": `SELECT * FROM "no_such_table"`}); code != http.StatusBadRequest || !strings.Contains(out["message"].(string), "ResourceNotFound") {
		t.Fatalf("a missing table: %d %v", code, out)
	}

	if code, out := do("GET", "/api/v1/connections/"+rw.ID+"/document/collections", nil); code != http.StatusOK {
		t.Fatalf("collections: %d %v", code, out)
	}

	call := mcpToolCaller(t, env)
	if msg, _ := call("dataport_document_statement", map[string]any{"connection": "ddb-ro", "statement": `UPDATE "t" SET "a" = 1 WHERE "k" = 'x'`}); msg == "" {
		t.Fatal("an agent wrote on a read-only connection")
	}
}
