package engine

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	dbsql "github.com/databricks/databricks-sql-go"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	register(databricksDriver{})
}

// databricksDriver talks to a Databricks SQL warehouse or cluster over
// HTTPS. The host is the workspace host name, the "http_path" option the
// warehouse's HTTP path and the database field the catalog; schemas are
// listed from it.
//
// The password is a personal access token, or with the "auth" option set to
// "m2m" the secret of a service principal whose client id is the username.
//
// Databricks has no transactions: every statement takes effect on its own
// and read-only runs rely on the statement checks, so the token should only
// hold the grants the connection is meant to have.
type databricksDriver struct{}

func (databricksDriver) Type() string      { return "databricks" }
func (databricksDriver) Dialect() Dialect  { return DialectSpark }
func (databricksDriver) DefaultPort() int  { return 443 }
func (databricksDriver) NonTransactional() {}

func (databricksDriver) UseTransaction(bool) bool { return false }

func (databricksDriver) CheckConnection(c *store.Connection) error {
	if strings.TrimSpace(c.Options["http_path"]) == "" {
		return errors.New("HTTP path is required")
	}

	switch c.Options["auth"] {
	case "", "token":
	case "m2m":
		if c.Username == "" && !c.UserCredentials {
			return errors.New("the client id is required, as the username")
		}
	default:
		return fmt.Errorf("unknown authentication %q", c.Options["auth"])
	}

	return nil
}

func (databricksDriver) Open(c *store.Connection, password string) (*sql.DB, error) {
	port := c.Port
	if port == 0 {
		port = 443
	}

	opts := []dbsql.ConnOption{
		dbsql.WithServerHostname(c.Host),
		dbsql.WithPort(port),
		dbsql.WithHTTPPath(strings.TrimSpace(c.Options["http_path"])),
		dbsql.WithUserAgentEntry("dataport"),
	}

	if c.Database != "" {
		opts = append(opts, dbsql.WithInitialNamespace(c.Database, ""))
	}

	if c.Options["auth"] == "m2m" {
		opts = append(opts, dbsql.WithClientCredentials(c.Username, password))
	} else {
		opts = append(opts, dbsql.WithAccessToken(password))
	}

	if c.Options["ssl"] == "skip-verify" {
		opts = append(opts, dbsql.WithSkipTLSHostVerify())
	}

	if c.ProxyURL != "" {
		dial, err := dialer(c)
		if err != nil {
			return nil, err
		}

		t := httpClient(dial).Transport
		if ht, ok := t.(*http.Transport); ok && c.Options["ssl"] == "skip-verify" {
			ht.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // admin opt-in
		}

		opts = append(opts, dbsql.WithTransport(t))
	}

	connector, err := dbsql.NewConnector(opts...)
	if err != nil {
		return nil, fmt.Errorf("databricks config; %w", err)
	}

	return sql.OpenDB(connector), nil
}

func (databricksDriver) BackendID(context.Context, *sql.Conn) (string, error) { return "", nil }

// Kill has nothing to do: the driver cancels the statement when the context
// ends.
func (databricksDriver) Kill(context.Context, *sql.DB, string) error { return nil }

func (databricksDriver) Prepare(context.Context, Runner, time.Duration) error { return nil }

func (databricksDriver) Query(ctx context.Context, tx Runner, stmt string, maxRows int) (*ResultSet, error) {
	rows, err := tx.QueryContext(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	return scanRows(rows, maxRows)
}

func (databricksDriver) CheckReadOnly(string) error { return nil }

// Reset has nothing to clear: a session keeps no state dataport relies on.
func (databricksDriver) Reset(context.Context, *sql.Conn) error { return nil }

func (databricksDriver) QuoteIdent(name string) string {
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// The catalog is read from information_schema, which Unity Catalog has. The
// legacy hive_metastore catalog has none; there the SHOW commands list it.

func (databricksDriver) Schemas(ctx context.Context, db Querier, _ *store.Connection) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT schema_name FROM information_schema.schemata
WHERE schema_name <> 'information_schema' ORDER BY schema_name`)
	if err != nil {
		rows, err = db.QueryContext(ctx, `SHOW SCHEMAS`)
		if err != nil {
			return nil, err
		}
	}
	defer func() { _ = rows.Close() }()

	return currentFirst(ctx, db, rows, `SELECT current_schema()`)
}

func (d databricksDriver) Objects(ctx context.Context, db Querier, schema string) ([]Object, error) {
	rows, err := db.QueryContext(ctx, `SELECT table_name,
  CASE WHEN table_type = 'VIEW' THEN 'view' WHEN table_type = 'MATERIALIZED_VIEW' THEN 'materialized_view' ELSE 'table' END
FROM information_schema.tables WHERE table_schema = ? ORDER BY table_name`, schema)
	if err != nil {
		return d.showTables(ctx, db, schema)
	}
	defer func() { _ = rows.Close() }()

	return scanObjects(rows)
}

func (d databricksDriver) showTables(ctx context.Context, db Querier, schema string) ([]Object, error) {
	rows, err := db.QueryContext(ctx, `SHOW TABLES IN `+d.QuoteIdent(schema))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []Object{}

	for rows.Next() {
		var (
			ns, name string
			temp     bool
		)

		if err := rows.Scan(&ns, &name, &temp); err != nil {
			return nil, err
		}

		if !temp {
			list = append(list, Object{Name: name, Kind: "table"})
		}
	}

	return list, rows.Err()
}

func (d databricksDriver) Columns(ctx context.Context, db Querier, schema, table string) ([]ColumnInfo, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.column_name, c.full_data_type, c.is_nullable = 'YES', COALESCE(c.column_default, ''),
  EXISTS (SELECT 1 FROM information_schema.table_constraints tc
    JOIN information_schema.key_column_usage k ON k.constraint_name = tc.constraint_name AND k.table_schema = tc.table_schema AND k.table_name = tc.table_name
    WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = c.table_schema AND tc.table_name = c.table_name AND k.column_name = c.column_name)
FROM information_schema.columns c
WHERE c.table_schema = ? AND c.table_name = ?
ORDER BY c.ordinal_position`, schema, table)
	if err != nil {
		return d.describe(ctx, db, schema, table)
	}
	defer func() { _ = rows.Close() }()

	return scanColumns(rows)
}

// describe reads the columns from DESCRIBE TABLE, which lists partition
// columns a second time after a "#" line.
func (d databricksDriver) describe(ctx context.Context, db Querier, schema, table string) ([]ColumnInfo, error) {
	rows, err := db.QueryContext(ctx, `DESCRIBE TABLE `+d.QuoteIdent(schema)+"."+d.QuoteIdent(table))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []ColumnInfo{}

	for rows.Next() {
		var (
			name, typ string
			comment   sql.NullString
		)

		if err := rows.Scan(&name, &typ, &comment); err != nil {
			return nil, err
		}

		if name == "" || strings.HasPrefix(name, "#") {
			break
		}

		list = append(list, ColumnInfo{Name: name, Type: typ, Nullable: true})
	}

	return list, rows.Err()
}

func (databricksDriver) Comments(ctx context.Context, q Querier, schema, table string) (string, map[string]string, error) {
	return scanComments(q.QueryContext(ctx, `SELECT NULL, comment FROM information_schema.tables WHERE table_schema = ? AND table_name = ?
UNION ALL
SELECT column_name, comment FROM information_schema.columns WHERE table_schema = ? AND table_name = ?`, schema, table, schema, table))
}

// ////////////////////////////////////////////
// structure

func (databricksDriver) Indexes(context.Context, Querier, string, string) ([]IndexInfo, error) {
	return []IndexInfo{}, nil
}

func (databricksDriver) ForeignKeys(context.Context, Querier, string, string) ([]ForeignKey, error) {
	return []ForeignKey{}, nil
}

func (d databricksDriver) DDL(ctx context.Context, db Querier, schema, table string, _ *TableStructure) (string, error) {
	ddl, err := queryString(ctx, db, "SHOW CREATE TABLE "+d.QuoteIdent(schema)+"."+d.QuoteIdent(table))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(ddl) + ";\n", nil
}

// Databricks explains without running; extended adds the logical plans.
func (databricksDriver) ExplainSupport() ExplainSupport {
	return ExplainSupport{Supported: true, Options: []string{"verbose"}, Formats: []string{"text"}}
}

func (d databricksDriver) Explain(ctx context.Context, run Runner, stmt string, o ExplainOptions, maxRows int) (string, *ResultSet, error) {
	q := "EXPLAIN FORMATTED " + stmt
	if o.Verbose {
		q = "EXPLAIN EXTENDED " + stmt
	}

	return queryPlan(ctx, d, run, q, maxRows)
}
