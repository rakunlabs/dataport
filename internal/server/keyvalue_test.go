package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/rakunlabs/dataport/internal/store"
)

// A Redis connection is browsed and changed through the key-value routes
// and tools under the grants of the SQL ones: read-only grants refuse
// writes and commands that write, production asks first, commands that
// change the session are refused, and calls are logged. It runs against
// DATAPORT_TEST_REDIS (host:port) with DATAPORT_TEST_REDIS_PASSWORD.
func TestKeyValue(t *testing.T) {
	host, port := liveAddr(t, "DATAPORT_TEST_REDIS")

	ctx := context.Background()
	env := newMCPEnv(t, "")

	pw, _ := env.srv.cipher.Encrypt(os.Getenv("DATAPORT_TEST_REDIS_PASSWORD"))
	conn := func(name string, set func(c *store.Connection)) *store.Connection {
		c := &store.Connection{Name: name, DBType: "redis", Host: host, Port: port, Database: "5", PasswordEnc: pw,
			Username: os.Getenv("DATAPORT_TEST_REDIS_USER"), Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
		if set != nil {
			set(c)
		}

		if err := env.st.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}

		return c
	}

	kv := conn("cache", nil)
	prod := conn("cache-prod", func(c *store.Connection) { c.Production = true })
	ro := conn("cache-ro", func(c *store.Connection) { c.ReadOnly = true })

	do := apiCaller(t, env)
	path := func(c *store.Connection, op string) string { return "/api/v1/connections/" + c.ID + "/kv/" + op }

	if code, out := do("POST", path(kv, "command"), map[string]any{"command": "FLUSHDB"}); code != http.StatusOK {
		t.Fatalf("flushdb: %d %v", code, out)
	}

	if code, out := do("POST", path(kv, "set"), map[string]any{"key": "user:1", "type": "hash", "value": map[string]any{"name": "ada"}, "ttl": 60}); code != http.StatusOK {
		t.Fatalf("set: %d %v", code, out)
	}

	if code, out := do("POST", path(kv, "command"), map[string]any{"command": `SET "user:2" "grace hopper"`}); code != http.StatusOK || out["reply"] != "OK" || out["write"] != true {
		t.Fatalf("command set: %d %v", code, out)
	}

	if code, out := do("POST", path(kv, "scan"), map[string]any{"pattern": "user:*"}); code != http.StatusOK || len(out["keys"].([]any)) != 2 {
		t.Fatalf("scan: %d %v", code, out)
	}

	if code, out := do("POST", path(kv, "get"), map[string]any{"key": "user:1"}); code != http.StatusOK || out["type"] != "hash" || out["ttl"].(float64) <= 0 {
		t.Fatalf("get: %d %v", code, out)
	}

	if code, out := do("GET", path(kv, "databases"), nil); code != http.StatusOK || out != nil {
		// The answer is a list, which do does not read into a map.
		t.Fatalf("databases: %d %v", code, out)
	}

	if code, out := do("POST", path(kv, "command"), map[string]any{"command": "SELECT 0"}); code != http.StatusBadRequest || !strings.Contains(out["message"].(string), "cannot run here") {
		t.Fatalf("select: %d %v", code, out)
	}

	if code, out := do("POST", path(ro, "command"), map[string]any{"command": "GET user:2"}); code != http.StatusOK || out["reply"] != "grace hopper" {
		t.Fatalf("read command on a read-only connection: %d %v", code, out)
	}

	if code, _ := do("POST", path(ro, "command"), map[string]any{"command": "DEL user:2"}); code != http.StatusForbidden {
		t.Fatalf("write command on a read-only connection: %d", code)
	}

	if code, _ := do("POST", path(ro, "delete"), map[string]any{"keys": []string{"user:2"}}); code != http.StatusForbidden {
		t.Fatalf("delete on a read-only connection: %d", code)
	}

	if code, out := do("POST", path(prod, "expire"), map[string]any{"key": "user:1", "ttl": 0}); code != http.StatusConflict || out["confirmation_required"] != true {
		t.Fatalf("unconfirmed expire on production: %d %v", code, out)
	}

	if code, out := do("POST", path(prod, "delete"), map[string]any{"keys": []string{"user:2"}, "confirm": true}); code != http.StatusOK || out["deleted"] != float64(1) {
		t.Fatalf("confirmed delete: %d %v", code, out)
	}

	logs, err := env.st.ListQueryLog(ctx, store.QueryLogFilter{ConnectionID: kv.ID})
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, l := range logs {
		seen[l.SQL] = true
	}

	for _, want := range []string{"db5 FLUSHDB", `db5 SET "user:2" "grace hopper"`, "get db5 user:1"} {
		if !seen[want] {
			t.Errorf("%q not logged: %v", want, seen)
		}
	}

	call := mcpToolCaller(t, env)

	if msg, out := call("dataport_kv_get", map[string]any{"connection": "cache", "key": "user:1"}); msg != "" || out["value"].(map[string]any)["type"] != "hash" {
		t.Fatalf("kv_get: %s %v", msg, out)
	}

	if msg, out := call("dataport_kv_command", map[string]any{"connection": "cache", "command": "HGET user:1 name"}); msg != "" || out["reply"] != "ada" {
		t.Fatalf("kv_command: %s %v", msg, out)
	}

	if msg, _ := call("dataport_kv_command", map[string]any{"connection": "cache-prod", "command": "DEL user:1"}); !strings.Contains(msg, "confirmation") {
		t.Fatalf("write command on production: %s", msg)
	}

	if msg, _ := call("dataport_kv_scan", map[string]any{"connection": "shop"}); !strings.Contains(msg, "use dataport_query") {
		t.Fatalf("kv tool on sql: %s", msg)
	}

	if msg, _ := call("dataport_query", map[string]any{"connection": "cache", "sql": "select 1"}); !strings.Contains(msg, "kv_") {
		t.Fatalf("sql tool on redis: %s", msg)
	}
}
