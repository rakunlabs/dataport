package engine

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestGivenValue(t *testing.T) {
	for _, c := range []struct {
		db, typ string
		in      any
		want    any
	}{
		{"postgres", "INT8", "9007199254740993", int64(9007199254740993)},
		{"postgres", "TEXT", int64(5), "5"},
		{"postgres", "TEXT", "", ""},
		{"postgres", "BOOL", "true", true},
		{"mysql", "TINYINT", true, 1},
		{"postgres", "NUMERIC", "0.12345678901234567890", "0.12345678901234567890"},
		{"postgres", "TEXT", nil, nil},
	} {
		if got := givenValue(c.db, c.typ)(c.in); got != c.want {
			t.Errorf("%v: %T %v", c, got, got)
		}
	}
	if got := givenValue("postgres", "BYTEA")(`\x00ff`).([]byte); len(got) != 2 || got[1] != 0xff {
		t.Error(got)
	}
	if got, ok := givenValue("postgres", "TIMESTAMPTZ")("2026-01-02T03:04:05Z").(time.Time); !ok || got.Year() != 2026 {
		t.Error(got)
	}
}

// TestGivenRowsPostgres writes plain values into typed columns.
func TestGivenRowsPostgres(t *testing.T) {
	if os.Getenv("DATAPORT_TEST_POSTGRES_DSN") == "" {
		t.Skip("DATAPORT_TEST_POSTGRES_DSN is not set")
	}
	port := 5432
	if _, rest, ok := strings.Cut(os.Getenv("DATAPORT_TEST_POSTGRES_DSN"), "@127.0.0.1:"); ok {
		digits, _, _ := strings.Cut(rest, "/")
		port = 0
		for _, d := range digits {
			port = port*10 + int(d-'0')
		}
	}
	ctx := context.Background()
	m := NewManager(store.Limits{}, time.Minute)
	defer m.Close()
	c := &store.Connection{ID: "pg", DBType: "postgres", Host: "127.0.0.1", Port: port, Username: "postgres", Database: "postgres", Options: map[string]string{"sslmode": "disable"}}
	exec := func(sql string) *ExecResult {
		t.Helper()
		res, err := m.Execute(ctx, c, "pw", ExecRequest{SQL: sql, MaxRows: 10})
		if err != nil || res.FirstError() != "" {
			t.Fatal(err, res)
		}
		return res
	}
	exec("DROP TABLE IF EXISTS given_rows; CREATE TABLE given_rows (id bigint PRIMARY KEY, n numeric(30,10), ok boolean, at timestamptz, day date, name text, code varchar(10), doc jsonb, raw bytea, uid uuid, note text DEFAULT 'd')")
	defer exec("DROP TABLE given_rows")
	target := notebook.Transfer{Schema: "public", Table: "given_rows", Batch: 100, Wipe: true, SkipError: "duplicate key"}
	row := func(id any) []any {
		return []any{id, "0.1234567891", true, "2026-01-02T03:04:05Z", "2026-01-02", "a", int64(7), map[string]any{"a": []any{int64(1)}}, `\x00ff`, "7b9f1d34-0000-4000-8000-000000000001"}
	}
	out, err := m.QueryTransfer(ctx, nil, "", c, "pw", QueryTransferRequest{Given: true, Target: target,
		Columns: []string{"id", "n", "ok", "at", "day", "name", "code", "doc", "raw", "uid"}, Rows: [][]any{row("9007199254740993"), row(int64(2)), row(int64(2)), {int64(3), nil, nil, nil, nil, nil, nil, nil, nil, nil}}})
	if err != nil || out.Inserted != 3 || out.Skipped != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	res := exec("SELECT id::text, n::text, ok, day::text, code, doc->'a'->>0, encode(raw, 'hex'), note FROM given_rows ORDER BY id DESC LIMIT 1")
	got := res.Results[0].Rows[0]
	for i, want := range []any{"9007199254740993", "0.1234567891", true, "2026-01-02", "7", "1", "00ff", "d"} {
		if got[i] != want {
			t.Errorf("column %d: %v, want %v", i, got[i], want)
		}
	}
	// No rows still empty the target.
	if out, err := m.QueryTransfer(ctx, nil, "", c, "pw", QueryTransferRequest{Given: true, Target: target}); err != nil || out.Inserted != 0 {
		t.Fatal(out, err)
	}
	if res := exec("SELECT count(*)::text FROM given_rows"); res.Results[0].Rows[0][0] != "0" {
		t.Fatal(res.Results[0].Rows)
	}
}
