package engine

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestQueryTransfer(t *testing.T) {
	root := t.TempDir()
	for file, seed := range map[string]string{
		"source.db": `CREATE TABLE source (id INTEGER, name TEXT); INSERT INTO source VALUES (1,'ada'), (2,'linus'), (3,'grace');`,
		"target.db": `CREATE TABLE target (id INTEGER PRIMARY KEY, name TEXT NOT NULL); INSERT INTO target VALUES(2,'existing');`,
	} {
		db, err := sql.Open("sqlite", filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(seed); err != nil {
			t.Fatal(err)
		}
		db.Close() //nolint:errcheck
	}
	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer ConfigureFiles("") //nolint:errcheck
	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()
	src := &store.Connection{ID: "src", DBType: "sqlite", Database: "source.db", ReadOnly: true}
	dst := &store.Connection{ID: "dst", DBType: "sqlite", Database: "target.db"}
	req := QueryTransferRequest{SQL: "SELECT id, name FROM source WHERE id > ?", Args: []any{0}, Target: notebook.Transfer{ConnectionID: "dst", Table: "target", Batch: 3, SkipError: "UNIQUE constraint", Mappings: []notebook.Mapping{{Source: "id", Target: "id", Type: "number"}, {Source: "name", Target: "name", Type: "string", Template: `{{ . | upper }}`}}}}
	result, err := m.QueryTransfer(context.Background(), src, "", dst, "", req)
	if err != nil || result.Inserted != 2 || result.Skipped != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	got, err := m.Execute(context.Background(), dst, "", ExecRequest{SQL: "SELECT name FROM target ORDER BY id", ReadOnly: true, MaxRows: 10})
	if err != nil || got.FirstError() != "" || len(got.Results[0].Rows) != 3 || got.Results[0].Rows[0][0] != "ADA" {
		t.Fatalf("%+v %v", got, err)
	}
	// A non-matching error must roll back the whole target transaction,
	// including the optional DELETE and the earlier successful batches.
	req.Target.Wipe = true
	req.Target.SkipError = ""
	req.Target.Batch = 1
	req.Target.Mappings[1].Template = "{{ . | lower }}"
	req.SQL = "SELECT id, CASE WHEN id=3 THEN NULL ELSE name END AS name FROM source"
	req.Args = nil
	result, err = m.QueryTransfer(context.Background(), src, "", dst, "", req)
	if err == nil || result.Inserted != 0 {
		t.Fatalf("%+v %v", result, err)
	}
	got, err = m.Execute(context.Background(), dst, "", ExecRequest{SQL: "SELECT name FROM target ORDER BY id", ReadOnly: true, MaxRows: 10})
	if err != nil || got.Results[0].Rows[0][0] != "ADA" {
		t.Fatal("failed transfer changed target", got, err)
	}
	req.SQL = "DELETE FROM source"
	if _, err := m.QueryTransfer(context.Background(), src, "", dst, "", req); err == nil {
		t.Fatal("write source allowed")
	}
	req.SQL = "SELECT id, name FROM source"
	req.Target.Mappings[1].Template = `{{- template "value" . -}}`
	if _, err := m.QueryTransfer(context.Background(), src, "", dst, "", req); err == nil {
		t.Fatal("recursive value template allowed")
	}
}

func TestParameterizedEngine(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(root, "params.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	db.Close() //nolint:errcheck
	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer ConfigureFiles("") //nolint:errcheck
	m := NewManager(store.Limits{}, time.Minute)
	defer m.Close()
	c := &store.Connection{ID: "p", DBType: "sqlite", Database: "params.db"}
	dangerous := "'; DROP TABLE t; --"
	r, err := m.Execute(context.Background(), c, "", ExecRequest{SQL: "SELECT ? AS value", Args: []any{dangerous}, ReadOnly: true, MaxRows: 1})
	if err != nil || r.FirstError() != "" || r.Results[0].Rows[0][0] != dangerous {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := m.Execute(context.Background(), c, "", ExecRequest{SQL: "SELECT ?; SELECT 2", Args: []any{dangerous}, ReadOnly: true, MaxRows: 1}); err == nil {
		t.Fatal("multiple parameterized statements accepted")
	}
}

func TestTransferMappings(t *testing.T) {
	columns := []string{"id", "name", "note"}
	targets := func(ms []notebook.Mapping) []string {
		var out []string
		for _, m := range ms {
			out = append(out, m.Source+">"+m.Target)
		}
		return out
	}
	got, err := transferMappings(notebook.Transfer{KeepUnmapped: true, Mappings: []notebook.Mapping{{Source: "name", Target: "first"}, {Source: "name", Target: "last"}}}, columns)
	if err != nil || !slices.Equal(targets(got), []string{"id>id", "name>first", "name>last", "note>note"}) {
		t.Fatalf("%v %v", targets(got), err)
	}
	if _, err := transferMappings(notebook.Transfer{KeepUnmapped: true, Mappings: []notebook.Mapping{{Source: "name", Target: "id"}}}, columns); err == nil {
		t.Fatal("duplicate target accepted")
	}
	if _, err := transferMappings(notebook.Transfer{KeepUnmapped: true, Mappings: []notebook.Mapping{{Source: "missing", Target: "x"}}}, columns); err == nil {
		t.Fatal("missing source accepted")
	}
	got, err = transferMappings(notebook.Transfer{}, columns)
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %v", got, err)
	}
}

// A transfer skips rows by several error
// texts or by any row error, reports the rows it skipped and stops past
// a limit; a source type reads values before the template.
func TestQueryTransferSkipsAndSameConnection(t *testing.T) {
	root := t.TempDir()
	for file, seed := range map[string]string{
		"src.db": `CREATE TABLE src (id INTEGER, name TEXT, born TEXT);
INSERT INTO src VALUES (1,'ada','10.12.1815'), (2,NULL,'1856-07-10'), (3,'grace','1906-12-09'), (4,'linus','1969-12-28');`,
		"dst.db": `CREATE TABLE dst (id INTEGER PRIMARY KEY, name TEXT NOT NULL CHECK (name <> 'grace'), born TEXT);
INSERT INTO dst VALUES (4,'old','');`,
	} {
		db, err := sql.Open("sqlite", filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(seed); err != nil {
			t.Fatal(err)
		}
		db.Close() //nolint:errcheck
	}
	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer ConfigureFiles("") //nolint:errcheck
	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()
	c := &store.Connection{ID: "src", DBType: "sqlite", Database: "src.db"}
	d := &store.Connection{ID: "dst", DBType: "sqlite", Database: "dst.db"}
	ctx := context.Background()
	base := notebook.Transfer{ConnectionID: "dst", Table: "dst", Batch: 10, KeepUnmapped: true,
		Mappings: []notebook.Mapping{{Source: "born", Target: "born", SourceType: "date", Template: `{{ .Year }}`}}}

	// One text matches only the duplicate key: the NOT NULL row fails.
	tr := base
	tr.SkipErrors = []string{"UNIQUE constraint"}
	if _, err := m.QueryTransfer(ctx, c, "", d, "", QueryTransferRequest{SQL: "SELECT id, name, born FROM src", Target: tr}); err == nil {
		t.Fatal("an unmatched row error was skipped")
	}

	// Several texts skip the NOT NULL, CHECK and UNIQUE rows.
	tr.SkipErrors = []string{"UNIQUE constraint", "NOT NULL constraint", "CHECK constraint"}
	out, err := m.QueryTransfer(ctx, c, "", d, "", QueryTransferRequest{SQL: "SELECT id, name, born FROM src", Target: tr})
	if err != nil || out.Inserted != 1 || out.Skipped != 3 || len(out.SkippedRows) != 3 {
		t.Fatalf("%+v %v", out, err)
	}
	if !strings.Contains(out.SkippedRows[0].Error, "constraint") || len(out.SkippedRows[0].Values) != 3 {
		t.Fatalf("%+v", out.SkippedRows)
	}
	got, err := m.Execute(ctx, d, "", ExecRequest{SQL: "SELECT born FROM dst WHERE id = 1", ReadOnly: true, MaxRows: 1})
	if err != nil || got.FirstError() != "" || got.Results[0].Rows[0][0] != "1815" {
		t.Fatalf("source type: %+v %v", got, err)
	}

	// Skipping every row error, past a limit the transfer stops and
	// changes nothing.
	tr = base
	tr.SkipAll, tr.MaxSkipped, tr.Wipe = true, 1, false
	if _, err := m.QueryTransfer(ctx, c, "", d, "", QueryTransferRequest{SQL: "SELECT id, name, born FROM src", Target: tr}); err == nil || !strings.Contains(err.Error(), "more than 1") {
		t.Fatal("limit ignored", err)
	}
	tr.MaxSkipped = 0
	out, err = m.QueryTransfer(ctx, c, "", d, "", QueryTransferRequest{SQL: "SELECT id, name, born FROM src", Target: tr})
	if err != nil || out.Inserted != 0 || out.Skipped != 4 {
		t.Fatalf("skip all: %+v %v", out, err)
	}

	// A missing table is no row error, even when every row error is skipped.
	tr.Table = "missing"
	if _, err := m.QueryTransfer(ctx, c, "", d, "", QueryTransferRequest{SQL: "SELECT id, name, born FROM src", Target: tr}); err == nil {
		t.Fatal("missing table skipped")
	}

	// Within one connection: a pool of one cannot read and write at once,
	// and a file database cannot commit past its own reader.
	single := NewManager(store.Limits{MaxOpen: 1}, time.Minute)
	defer single.Close()
	if _, err := single.QueryTransfer(ctx, c, "", c, "", QueryTransferRequest{SQL: "SELECT id, born FROM src", Target: base}); err == nil || !strings.Contains(err.Error(), "pool") {
		t.Fatal(err)
	}
	if _, err := m.QueryTransfer(ctx, c, "", c, "", QueryTransferRequest{SQL: "SELECT id, born FROM src", Target: base}); err == nil || !strings.Contains(err.Error(), "INSERT") {
		t.Fatal(err)
	}
}

// Rows waiting in a batch keep their own values: a source read into reused
// scan targets must not leave every queued row holding the last one read,
// as saz once did. Text, blobs, numbers and NULLs are checked row by row
// for a table copy and a query transfer, with batches of several rows.
func TestTransferBatchesKeepRowValues(t *testing.T) {
	root := t.TempDir()
	var seed strings.Builder
	seed.WriteString("CREATE TABLE src (id INTEGER PRIMARY KEY, name TEXT, data BLOB, amount REAL);\n")
	for i := 1; i <= 25; i++ {
		name, data := fmt.Sprintf("'name-%d'", i), fmt.Sprintf("X'%02x%02x'", i, 255-i)
		if i%7 == 0 {
			name, data = "NULL", "NULL"
		}
		fmt.Fprintf(&seed, "INSERT INTO src VALUES (%d, %s, %s, %d.5);\n", i, name, data, i)
	}
	for file, stmts := range map[string]string{
		"src.db": seed.String(),
		"dst.db": "CREATE TABLE copy (id INTEGER PRIMARY KEY, name TEXT, data BLOB, amount REAL);",
	} {
		db, err := sql.Open("sqlite", filepath.Join(root, file))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(stmts); err != nil {
			t.Fatal(err)
		}
		db.Close() //nolint:errcheck
	}
	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer ConfigureFiles("") //nolint:errcheck
	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()
	ctx := context.Background()
	src := &store.Connection{ID: "src", DBType: "sqlite", Database: "src.db"}
	dst := &store.Connection{ID: "dst", DBType: "sqlite", Database: "dst.db"}

	const check = "SELECT id, name, hex(data), amount FROM %s ORDER BY id"
	want, err := m.Execute(ctx, src, "", ExecRequest{SQL: fmt.Sprintf(check, "src"), ReadOnly: true, MaxRows: 100})
	if err != nil || want.FirstError() != "" {
		t.Fatal(want, err)
	}
	same := func(label string) {
		t.Helper()
		got, err := m.Execute(ctx, dst, "", ExecRequest{SQL: fmt.Sprintf(check, "copy"), ReadOnly: true, MaxRows: 100})
		if err != nil || got.FirstError() != "" {
			t.Fatal(got, err)
		}
		if fmt.Sprint(got.Results[0].Rows) != fmt.Sprint(want.Results[0].Rows) {
			t.Fatalf("%s copied other values:\ngot  %v\nwant %v", label, got.Results[0].Rows, want.Results[0].Rows)
		}
	}

	err = m.Transfer(ctx, src, "", dst, "", TransferRequest{Tables: []string{"src"}, Create: true, Data: true}, func(p TransferProgress) {
		if p.Error != "" {
			t.Errorf("table copy: %s", p.Error)
		}
	})
	if err != nil || t.Failed() {
		t.Fatal(err)
	}
	if got, err := m.Execute(ctx, dst, "", ExecRequest{SQL: "DROP TABLE copy; ALTER TABLE src RENAME TO copy"}); err != nil || got.FirstError() != "" {
		t.Fatal(got, err)
	}
	same("table copy")

	for _, batch := range []int{1, 4, 10, 100} {
		tr := notebook.Transfer{ConnectionID: "dst", Table: "copy", Batch: batch, Wipe: true}
		out, err := m.QueryTransfer(ctx, src, "", dst, "", QueryTransferRequest{SQL: "SELECT id, name, data, amount FROM src", Target: tr})
		if err != nil || out.Inserted != 25 {
			t.Fatalf("batch %d: %+v %v", batch, out, err)
		}
		same(fmt.Sprintf("query transfer, batch %d", batch))
	}
}
