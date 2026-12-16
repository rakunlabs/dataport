package engine

import (
	"context"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/store"
)

func TestCassandraChecks(t *testing.T) {
	d := cassandraDriver{}

	if err := d.CheckStatement("USE app"); err == nil {
		t.Error("USE should be refused")
	}

	if err := d.CheckConnection(&store.Connection{Options: map[string]string{"consistency": "sometimes"}}); err == nil {
		t.Error("an unknown consistency should be refused")
	}

	if err := d.CheckConnection(&store.Connection{Options: map[string]string{"consistency": "local_one"}}); err != nil {
		t.Error(err)
	}

	if _, err := CountSQL(d, "SELECT * FROM ks.t"); err == nil {
		t.Error("CQL has no subqueries to count")
	}

	if _, err := Validate(d, "INSERT INTO ks.t (a) VALUES (1)", true); err == nil {
		t.Error("a write should be refused on a read-only run")
	}

	if _, err := Validate(d, "SELECT * FROM ks.t; DESCRIBE KEYSPACES", true); err != nil {
		t.Error(err)
	}

	batch := "INSERT INTO ks.a (k) VALUES (1);\nBEGIN UNLOGGED BATCH\n  INSERT INTO ks.t (k) VALUES ('a;b');\n  UPDATE ks.t SET v = 1 WHERE k = 'c';\nAPPLY BATCH;\nSELECT * FROM ks.t"
	if got := SplitScript(d, batch); len(got) != 3 || !strings.HasPrefix(got[1], "BEGIN UNLOGGED BATCH") || !strings.HasSuffix(got[1], "APPLY BATCH") {
		t.Errorf("batch split: %q", got)
	}

	if _, err := Validate(d, batch, false); err != nil {
		t.Errorf("a batch should run: %v", err)
	}

	if _, err := Validate(d, batch, true); err == nil {
		t.Error("a batch should be refused on a read-only run")
	}

	if Classify(d, "BEGIN BATCH INSERT INTO ks.t (k) VALUES (1); APPLY BATCH") != RiskWrite {
		t.Error("a batch writes")
	}

	if Editable("cassandra") || Editable("scylladb") || !SupportsProxy("scylladb") {
		t.Error("cassandra is not editable in the grid, and takes a proxy")
	}
}

// TestCassandraLive runs against DATAPORT_TEST_CASSANDRA (host:port), a
// Cassandra or ScyllaDB node without an account.
func TestCassandraLive(t *testing.T) {
	addr := os.Getenv("DATAPORT_TEST_CASSANDRA")
	if addr == "" {
		t.Skip("DATAPORT_TEST_CASSANDRA is not set")
	}

	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()

	host, port, _ := strings.Cut(addr, ":")
	c := &store.Connection{ID: "cql", DBType: "cassandra", Host: host, Database: "dp_test", Options: map[string]string{"consistency": "ONE"}, UpdatedAt: 1}
	c.Port, _ = strconv.Atoi(port)

	ctx := context.Background()

	if err := m.Test(ctx, c, ""); err != nil {
		t.Fatal(err)
	}

	exec := func(sql string, ro bool) *ExecResult {
		t.Helper()

		res, err := m.Execute(ctx, c, "", ExecRequest{SQL: sql, ReadOnly: ro, MaxRows: 100, Timeout: 60 * time.Second})
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}

		for _, r := range res.Results {
			if r.Error != "" {
				t.Fatalf("%s: %s", r.Statement, r.Error)
			}
		}

		return res
	}

	exec(`CREATE KEYSPACE IF NOT EXISTS dp_test WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}`, false)
	exec(`DROP TABLE IF EXISTS dp_test.events`, false)
	exec(`CREATE TABLE dp_test.events (tenant text, at timestamp, id uuid, tags set<text>, attrs map<text, int>, payload blob, score double, pair tuple<int, text>,
PRIMARY KEY ((tenant), at, id)) WITH CLUSTERING ORDER BY (at DESC, id ASC)`, false)
	exec(`INSERT INTO dp_test.events (tenant, at, id, tags, attrs, payload, score) VALUES ('acme', '2026-01-02T03:04:05Z', 6b21a370-0000-4000-8000-000000000001,
{'a', 'b'}, {'x': 1}, 0x0102, 1.5); UPDATE dp_test.events SET pair = (7, 'seven') WHERE tenant = 'acme' AND at = '2026-01-02T03:04:05Z'
AND id = 6b21a370-0000-4000-8000-000000000001; INSERT INTO dp_test.events (tenant, at, id) VALUES ('acme', '2026-01-01T00:00:00Z', 6b21a370-0000-4000-8000-000000000002)`, false)

	exec(`BEGIN BATCH
  INSERT INTO dp_test.events (tenant, at, id) VALUES ('batch', '2026-01-03T00:00:00Z', 6b21a370-0000-4000-8000-000000000003);
  INSERT INTO dp_test.events (tenant, at, id) VALUES ('batch', '2026-01-04T00:00:00Z', 6b21a370-0000-4000-8000-000000000004);
APPLY BATCH`, false)

	if b := exec(`SELECT id FROM dp_test.events WHERE tenant = 'batch'`, true); len(b.Results[0].Rows) != 2 {
		t.Fatalf("batch: %+v", b.Results[0])
	}

	res := exec(`SELECT tenant, at, id, tags, attrs, payload, score, pair FROM dp_test.events WHERE tenant = 'acme'`, true)
	rs := res.Results[0]

	if rs.Kind != "rows" || len(rs.Rows) != 2 {
		t.Fatalf("select: %+v", rs)
	}

	row := rs.Rows[0]
	want := []any{"acme", "2026-01-02T03:04:05Z", "6b21a370-0000-4000-8000-000000000001", `["a","b"]`, `{"x":1}`, "0x0102", 1.5, `[7,"seven"]`}

	for i, w := range want {
		if row[i] != w {
			t.Errorf("column %s: %#v, want %#v", rs.Columns[i].Name, row[i], w)
		}
	}

	if rs.Columns[3].Type != "set<text>" || rs.Columns[4].Type != "map<text, int>" {
		t.Errorf("types: %+v", rs.Columns)
	}

	// The second row sets only its key: every other column is null, not
	// "" or 0.
	for i := 3; i < len(rs.Rows[1]); i++ {
		if rs.Rows[1][i] != nil {
			t.Errorf("%s should be null: %#v", rs.Columns[i].Name, rs.Rows[1][i])
		}
	}

	if _, err := m.Execute(ctx, c, "", ExecRequest{SQL: "DELETE FROM dp_test.events WHERE tenant = 'acme'", ReadOnly: true, MaxRows: 1, Timeout: time.Second}); err == nil {
		t.Fatal("a delete should be refused on a read-only run")
	}

	schemas, err := m.Schemas(ctx, c, "")
	if err != nil || len(schemas) == 0 || schemas[0] != "dp_test" || slices.Contains(schemas, "system") {
		t.Fatalf("schemas: %v %v", schemas, err)
	}

	objects, err := m.Objects(ctx, c, "", "dp_test")
	if err != nil || len(objects) != 1 || objects[0].Name != "events" {
		t.Fatalf("objects: %+v %v", objects, err)
	}

	cols, err := m.Columns(ctx, c, "", "dp_test", "events")
	if err != nil || len(cols) != 8 {
		t.Fatalf("columns: %+v %v", cols, err)
	}

	names := make([]string, len(cols))
	for i, col := range cols {
		names[i] = col.Name
	}

	if strings.Join(names[:3], ",") != "tenant,at,id" || !cols[0].PrimaryKey || !cols[2].PrimaryKey || cols[3].PrimaryKey {
		t.Fatalf("key columns first: %v %+v", names, cols[:4])
	}

	// More rows than max rows: the result says it was cut.
	many, err := m.Execute(ctx, c, "", ExecRequest{SQL: "SELECT * FROM system_schema.columns", ReadOnly: true, MaxRows: 5, Timeout: 30 * time.Second})
	if err != nil || len(many.Results[0].Rows) != 5 || !many.Results[0].Truncated {
		t.Fatalf("truncation: %+v %v", many.Results[0], err)
	}

	// An import writes a row a statement: CQL has no multi-row VALUES.
	imp, err := m.Import(ctx, c, "", ImportRequest{Schema: "dp_test", Table: "events", Columns: []string{"tenant", "at", "id"},
		Rows:    [][]any{{"imp", "2026-02-01T00:00:00Z", "6b21a370-0000-4000-8000-000000000010"}, {"imp", "2026-02-02T00:00:00Z", "6b21a370-0000-4000-8000-000000000011"}},
		Timeout: 30 * time.Second})
	if err != nil || imp.Inserted != 2 {
		t.Fatalf("import: %+v %v", imp, err)
	}

	bad, err := m.Execute(ctx, c, "", ExecRequest{SQL: "SELECT * FROM dp_test.nope", ReadOnly: true, MaxRows: 1, Timeout: 10 * time.Second})
	if err != nil || bad.Results[0].Error == "" {
		t.Fatalf("a missing table should fail its statement: %+v %v", bad, err)
	}
}

func TestCassandraAuthError(t *testing.T) {
	err := errors.New("gocql: unable to create session: unable to discover protocol version: Provided username cassandra and/or password are incorrect")
	if !isAuthError(err) {
		t.Fatal("a refused cassandra account should be an auth error")
	}
}
