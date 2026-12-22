package engine

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/sijms/go-ora/v2/configurations"

	"github.com/rakunlabs/dataport/internal/store"
)

func TestOracleSplit(t *testing.T) {
	d := oracleDriver{}

	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"plain", "select 1 from dual; select 2 from dual;", []string{"select 1 from dual", "select 2 from dual"}},
		{"block", "begin\n  null;\n  null;\nend;\n/\nselect 1 from dual", []string{"begin\n  null;\n  null;\nend;", "select 1 from dual"}},
		{"block at end", "declare x number; begin x := 1; end;", []string{"declare x number; begin x := 1; end;"}},
		{"procedure", "create or replace procedure p as begin null; end;\n/\n", []string{"create or replace procedure p as begin null; end;"}},
		{"q quote", "select q'[a;b]' from dual; select 2 from dual", []string{"select q'[a;b]' from dual", "select 2 from dual"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := d.Split(tt.in); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Split() = %#v, want %#v", got, tt.want)
			}
		})
	}

	if _, err := Validate(d, "begin null; end;", false); err != nil {
		t.Fatalf("a PL/SQL block is not a transaction: %v", err)
	}

	if _, err := Validate(d, "select * from t@remote", true); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("database link on read-only: %v", err)
	}

	if _, err := Validate(d, "select 'a@b' from dual", true); err != nil {
		t.Fatalf("@ in a string is not a link: %v", err)
	}
}

func TestODBCConnString(t *testing.T) {
	got := odbcConnString("DSN=bas;", "me", "p;w")
	if want := "DSN=bas;UID=me;PWD={p;w}"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	if got := odbcConnString("DSN=x", "", "a}b c"); got != "DSN=x;PWD={a}}b c}" {
		t.Fatalf("got %q", got)
	}
}

func TestExtraParams(t *testing.T) {
	c := &store.Connection{DBType: "postgres", Options: map[string]string{"params": "application_name = reporting\n# note\ntarget_session_attrs=read-write&search_path=app,public"}}
	if err := CheckConnection(&store.Connection{DBType: c.DBType, Host: "h", Options: c.Options}); err != nil {
		t.Fatal(err)
	}

	got, err := extraParams(c.Options, paramDeny["postgres"]...)
	if err != nil {
		t.Fatal(err)
	}

	want := [][2]string{{"application_name", "reporting"}, {"target_session_attrs", "read-write"}, {"search_path", "app,public"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}

	for typ, params := range map[string]string{"postgres": "Host=evil", "mssql": "server=evil", "mssql ": "Data Source=evil", "mysql": "time_zone='+03:00'", "postgres ": "noequals", "oracle": "a=b"} {
		if err := CheckConnection(&store.Connection{DBType: strings.TrimSpace(typ), Host: "h", Options: map[string]string{"params": params}}); err == nil {
			t.Fatalf("%s %q passed the check", typ, params)
		}
	}
}

func TestOracleDescriptor(t *testing.T) {
	const desc = "(DESCRIPTION=(LOAD_BALANCE=on)(ADDRESS_LIST=(ADDRESS=(PROTOCOL=TCP)(HOST=db1.example.com)(PORT=1521))" +
		"(ADDRESS=(PROTOCOL=TCP)(HOST=db2.example.com)(PORT=1522)))(CONNECT_DATA=(SERVICE_NAME=app.example.com)))"

	for _, raw := range []string{desc, "APP =\n  " + desc + "\n", "jdbc:oracle:thin:@" + desc} {
		if got := oracleDescriptor(raw); got != desc {
			t.Fatalf("oracleDescriptor(%q) = %q", raw, got)
		}
	}

	c := &store.Connection{DBType: "oracle", Options: map[string]string{"descriptor": desc, "sid": "X"}}
	if err := CheckConnection(c); err != nil {
		t.Fatalf("check: %v", err)
	}

	cfg, err := configurations.ParseConfig(oracleDescriptorURL(desc, "me", "p@ss/w,rd", map[string]string{"SID": "X", "PROGRAM": "dataport"}))
	if err != nil {
		t.Fatal(err)
	}

	if len(cfg.Servers) != 2 || cfg.Servers[1].Addr != "db2.example.com" || cfg.Servers[1].Port != 1522 {
		t.Fatalf("servers: %+v", cfg.Servers)
	}

	if cfg.ServiceName != "app.example.com" || cfg.SID != "" || cfg.Password != "p@ss/w,rd" || cfg.UserID != "me" {
		t.Fatalf("config: service %q sid %q user %q", cfg.ServiceName, cfg.SID, cfg.UserID)
	}

	for _, bad := range []string{"db.example.com:1521/app", "(DESCRIPTION=(ADDRESS=(HOST=x)"} {
		c.Options["descriptor"] = bad
		if err := CheckConnection(c); err == nil {
			t.Fatalf("%q passed the check", bad)
		}
	}
}

func TestODBCDialectGuess(t *testing.T) {
	for dsn, want := range map[string]string{
		"Driver={Ingres};Server=@db,tcp_ip,II;Database=app": "ingres",
		"DRIVER={Actian Vector};SERVER=x":                   "ingres",
		"Driver={IBM DB2 ODBC DRIVER};Database=x":           "db2",
		"DSN=warehouse":                                     "",
	} {
		if got := guessODBCDialect(dsn); got != want {
			t.Fatalf("%q: got %q, want %q", dsn, got, want)
		}
	}

	d := (odbcDriver{}).ForConnection(&store.Connection{Options: map[string]string{"dsn": "Driver={Ingres}", "dialect": "db2"}}).(odbcDriver)
	if d.dialect != "db2" {
		t.Fatalf("the dialect option should win, got %q", d.dialect)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() //nolint:errcheck

	if _, err := db.Exec(`CREATE TABLE iitables (table_owner TEXT, table_name TEXT, table_type TEXT, system_use TEXT);
INSERT INTO iitables VALUES ('ingres  ', 'orders  ', 'T', 'U'), ('$ingres', 'iirelation', 'T', 'S')`); err != nil {
		t.Fatal(err)
	}

	got, err := odbcDialects[""].catalog.Schemas(context.Background(), db)
	if err != nil || !reflect.DeepEqual(got, []string{"ingres"}) {
		t.Fatalf("schemas %v, %v", got, err)
	}

	objs, err := odbcDialects[""].catalog.Objects(context.Background(), db, "ingres")
	if err != nil || len(objs) != 1 || objs[0].Name != "orders" {
		t.Fatalf("objects %+v, %v", objs, err)
	}
}

func TestRuns(t *testing.T) {
	m := NewManager(store.Limits{MaxOpen: 1}, time.Minute)
	c := &store.Connection{ID: "c1", DBType: "postgres"}

	stopped := false
	done := m.track(ExecRequest{QueryID: "q1", UserID: "alice", SQL: "ALTER USER bob PASSWORD 'secret'", Source: "mcp"}, c, func() { stopped = true })
	defer m.track(ExecRequest{QueryID: "q2", UserID: "bob", SQL: "SELECT 1"}, c, func() {})()

	runs := m.Runs(context.Background(), "alice")
	if len(runs) != 1 || runs[0].QueryID != "q1" || runs[0].ConnectionID != "c1" || runs[0].Source != "mcp" || runs[0].StartedAt == 0 {
		t.Fatalf("runs %+v", runs)
	}

	if strings.Contains(runs[0].SQL, "secret") {
		t.Fatalf("password listed: %q", runs[0].SQL)
	}

	if m.Cancel(context.Background(), "bob", "q1") || stopped {
		t.Fatal("another user stopped the run")
	}

	if !m.Cancel(context.Background(), "alice", "q1") || !stopped {
		t.Fatal("the run was not stopped")
	}

	done()

	if runs := m.Runs(context.Background(), "alice"); len(runs) != 0 {
		t.Fatalf("finished run still listed: %+v", runs)
	}
}

func TestResolveFile(t *testing.T) {
	root := t.TempDir()
	data := filepath.Join(root, "data")
	outside := t.TempDir()

	for _, p := range []string{filepath.Join(root, "a.db"), filepath.Join(data, "dataport.db"), filepath.Join(outside, "x.db")} {
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		_ = os.WriteFile(p, nil, 0o600)
	}

	_ = os.Symlink(filepath.Join(outside, "x.db"), filepath.Join(root, "link.db"))

	if err := ConfigureFiles(root, data); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ConfigureFiles("") }()

	ok := []string{"a.db", filepath.Join(root, "a.db")}
	bad := []string{"../x.db", filepath.Join(outside, "x.db"), "link.db", "data/dataport.db", "missing.db", "a.db?mode=rwc", "a%2edb", ""}

	for _, p := range ok {
		if _, err := resolveFile(p, false); err != nil {
			t.Errorf("resolveFile(%q) = %v, want ok", p, err)
		}
	}

	for _, p := range bad {
		if got, err := resolveFile(p, false); err == nil {
			t.Errorf("resolveFile(%q) = %q, want an error", p, got)
		}
	}

	_ = ConfigureFiles("")

	if _, err := resolveFile("a.db", false); !errors.Is(err, ErrFilesDisabled) {
		t.Errorf("disabled: %v", err)
	}
}

func TestSQLiteEngine(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "shop.db")

	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := seed.Exec(`CREATE TABLE customers (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE orders (id INTEGER PRIMARY KEY, customer_id INTEGER REFERENCES customers(id), total REAL);
CREATE INDEX orders_customer ON orders(customer_id);
INSERT INTO customers VALUES (1, 'Ada'), (2, 'Linus');`); err != nil {
		t.Fatal(err)
	}

	_ = seed.Close()

	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ConfigureFiles("") }()

	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()

	ctx := context.Background()
	c := &store.Connection{ID: "s", DBType: "sqlite", Database: "shop.db", UpdatedAt: 1}

	if err := CheckConnection(c); err != nil {
		t.Fatal(err)
	}

	if err := m.Test(ctx, c, ""); err != nil {
		t.Fatal(err)
	}

	run := func(q string, ro bool) (*ExecResult, error) {
		return m.Execute(ctx, c, "", ExecRequest{SQL: q, ReadOnly: ro, MaxRows: 10, Timeout: 5 * time.Second})
	}

	res, err := run("select id, name from customers order by id", true)
	if err != nil || res.FirstError() != "" || len(res.Results[0].Rows) != 2 {
		t.Fatalf("select: %v %+v", err, res)
	}

	// The keyword check lets a WITH through; query_only stops the write.
	res, err = run("with x as (select 1) insert into customers select 3, 'x' from x", true)
	if err == nil && res.FirstError() == "" {
		t.Fatal("read-only run wrote")
	}

	if _, err := run("attach database 'other.db' as o", false); err == nil {
		t.Fatal("ATTACH was allowed")
	}

	res, err = run("insert into orders (customer_id, total) values (1, 9.5); update customers set name = 'Ada L.' where id = 1", false)
	if err != nil || !res.Committed {
		t.Fatalf("write: %v %+v", err, res)
	}

	schemas, err := m.Schemas(ctx, c, "")
	if err != nil || !reflect.DeepEqual(schemas, []string{"main"}) {
		t.Fatalf("schemas: %v %v", schemas, err)
	}

	objects, err := m.Objects(ctx, c, "", "main")
	if err != nil || len(objects) != 2 {
		t.Fatalf("objects: %v %v", objects, err)
	}

	st, err := m.Structure(ctx, c, "", "main", "orders")
	if err != nil {
		t.Fatal(err)
	}

	if !st.Columns[0].PrimaryKey || len(st.ForeignKeys) != 1 || st.ForeignKeys[0].RefTable != "customers" || len(st.Indexes) == 0 || st.DDL == "" {
		t.Fatalf("structure: %+v", st)
	}

	edit, err := m.ApplyEdits(ctx, c, "", EditRequest{
		Schema: "main", Table: "customers", Timeout: 5 * time.Second,
		Edits: []RowEdit{{Op: "update", Key: map[string]any{"id": 2}, Values: map[string]any{"name": "Linus T."}}},
	})
	if err != nil || edit.Affected != 1 {
		t.Fatalf("edit: %v %+v", err, edit)
	}

	// A numbered key is marked, so a new row leaves it to the database.
	if _, err := run("create table shapes (id integer primary key autoincrement, w int)", false); err != nil {
		t.Fatal(err)
	}

	cols, err := m.Columns(ctx, c, "", "main", "shapes")
	if err != nil || len(cols) != 2 || cols[0].Auto != "identity" || cols[1].Auto != "" {
		t.Fatalf("auto columns: %+v %v", cols, err)
	}
}

func TestPostgresLocks(t *testing.T) {
	for stmt, want := range map[string]bool{
		"SELECT * FROM t FOR UPDATE":                    true,
		"select * from t for no key update skip locked": true,
		"SELECT * FROM t FOR SHARE OF t":                true,
		"SELECT * FROM t FOR KEY SHARE;":                true,
		"SELECT * FROM t":                               false,
		"SELECT 'for update' FROM t":                    false,
		"SELECT * FROM t -- for update":                 false,
		"SELECT * FROM t FOR READ ONLY":                 false,
	} {
		if got := locks(stmt); got != want {
			t.Errorf("locks(%q) = %v, want %v", stmt, got, want)
		}
	}
}

func TestDatabricks(t *testing.T) {
	d := databricksDriver{}

	got := Split("select 'a\\';b' as `x;y`; select \"c;d\"", d.Dialect())
	if want := []string{"select 'a\\';b' as `x;y`", `select "c;d"`}; !reflect.DeepEqual(got, want) {
		t.Fatalf("split: %q", got)
	}

	if got := Literal(d, "string", `it's C:\`); got != `'it\'s C:\\'` {
		t.Fatalf("literal: %s", got)
	}

	if got := d.QuoteIdent("a`b"); got != "`a``b`" {
		t.Fatalf("quote: %s", got)
	}

	c := &store.Connection{DBType: "databricks", Host: "adb-1.azuredatabricks.net", Options: map[string]string{}}
	if err := CheckConnection(c); err == nil {
		t.Fatal("missing http path passed")
	}

	c.Options["http_path"] = "/sql/1.0/warehouses/abc"
	if err := CheckConnection(c); err != nil {
		t.Fatal(err)
	}

	c.Options["auth"] = "m2m"
	if err := CheckConnection(c); err == nil {
		t.Fatal("m2m without client id passed")
	}

	if _, err := Validate(d, "DELETE FROM t", true); err == nil {
		t.Fatal("read-only run accepted a delete")
	}

	if got := MapType("postgres", "databricks", "character varying(20)"); got != "string" {
		t.Fatalf("map type: %s", got)
	}
}
