package engine

import (
	"context"
	"crypto/tls"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	register(cassandraDriver{})
	register(cassandraDriver{typ: "scylladb"})
}

// cassandraDriver talks to Apache Cassandra and ScyllaDB (and Amazon
// Keyspaces, Azure Cosmos DB for Cassandra) in CQL. The database field is
// the keyspace shown first; every keyspace the account reads is listed.
// The host is one contact point or several, comma-separated; the "dc"
// option names the local data center to prefer, and "consistency" the
// level reads and writes use (LOCAL_QUORUM when empty).
//
// CQL has no transactions: every statement takes effect on its own, and a
// read-only run is held to SELECT, DESCRIBE and the like by the statement
// checks. USE is refused, as the pool shares sessions; name the keyspace
// in the statement.
type cassandraDriver struct{ typ string }

func (d cassandraDriver) Type() string {
	if d.typ != "" {
		return d.typ
	}

	return "cassandra"
}

func (cassandraDriver) Dialect() Dialect  { return DialectStandard }
func (cassandraDriver) DefaultPort() int  { return 9042 }
func (cassandraDriver) NonTransactional() {}

func (cassandraDriver) UseTransaction(bool) bool { return false }

func (cassandraDriver) CheckConnection(c *store.Connection) error {
	if _, err := cqlConsistency(c.Options["consistency"]); err != nil {
		return err
	}

	switch c.Options["ssl"] {
	case "", "false", "true", "skip-verify":
	default:
		return fmt.Errorf("unknown TLS setting %q", c.Options["ssl"])
	}

	return nil
}

func cqlConsistency(s string) (gocql.Consistency, error) {
	if strings.TrimSpace(s) == "" {
		return gocql.LocalQuorum, nil
	}

	c, err := gocql.ParseConsistencyWrapper(strings.ToUpper(strings.TrimSpace(s)))
	if err != nil {
		return 0, fmt.Errorf("unknown consistency %q", s)
	}

	return c, nil
}

func (d cassandraDriver) Open(c *store.Connection, password string) (*sql.DB, error) {
	cluster, err := cqlCluster(c, password)
	if err != nil {
		return nil, err
	}

	return sql.OpenDB(&cqlConnector{cluster: cluster}), nil
}

func cqlCluster(c *store.Connection, password string) (*gocql.ClusterConfig, error) {
	var hosts []string

	for h := range strings.SplitSeq(c.Host, ",") {
		if h = strings.TrimSpace(h); h != "" {
			hosts = append(hosts, h)
		}
	}

	if len(hosts) == 0 {
		return nil, errors.New("host is required")
	}

	cluster := gocql.NewCluster(hosts...)
	cluster.Timeout = 30 * time.Second
	cluster.ConnectTimeout = 10 * time.Second
	cluster.NumConns = 1

	if c.Port > 0 {
		cluster.Port = c.Port
	}

	consistency, err := cqlConsistency(c.Options["consistency"])
	if err != nil {
		return nil, err
	}

	cluster.Consistency = consistency

	if c.Username != "" {
		cluster.Authenticator = gocql.PasswordAuthenticator{Username: c.Username, Password: password}
	}

	if dc := strings.TrimSpace(c.Options["dc"]); dc != "" {
		cluster.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy(dc))
	}

	switch c.Options["ssl"] {
	case "true":
		cluster.SslOpts = &gocql.SslOptions{Config: &tls.Config{MinVersion: tls.VersionTLS12}, EnableHostVerification: true}
	case "skip-verify":
		cluster.SslOpts = &gocql.SslOptions{Config: &tls.Config{InsecureSkipVerify: true}} //nolint:gosec // admin opt-in
	}

	dial, err := dialer(c)
	if err != nil {
		return nil, err
	}

	if dial != nil {
		cluster.Dialer = dialFunc(dial)
		// Through a proxy only the contact points can be reached: the
		// addresses the cluster gossips are its private ones.
		cluster.DisableInitialHostLookup = true
		cluster.HostFilter = gocql.WhiteListHostFilter(hosts...)
	}

	return cluster, nil
}

func (cassandraDriver) BackendID(context.Context, *sql.Conn) (string, error) { return "", nil }

// Kill has nothing to do: a statement ends when its context does.
func (cassandraDriver) Kill(context.Context, *sql.DB, string) error { return nil }

func (cassandraDriver) Prepare(context.Context, Runner, time.Duration) error { return nil }

func (cassandraDriver) Query(ctx context.Context, tx Runner, stmt string, maxRows int) (*ResultSet, error) {
	rows, err := tx.QueryContext(ctx, stmt)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	return scanRows(rows, maxRows)
}

func (cassandraDriver) CheckReadOnly(string) error { return nil }

// CheckStatement refuses USE: sessions are pooled and shared, so a changed
// keyspace would follow the next request.
func (cassandraDriver) CheckStatement(stmt string) error {
	if FirstKeyword(stmt, DialectStandard) == "USE" {
		return errors.New("USE is not allowed; name the keyspace in the statement, as keyspace.table")
	}

	return nil
}

func (cassandraDriver) Reset(context.Context, *sql.Conn) error { return nil }

// Split keeps a batch, BEGIN [UNLOGGED | COUNTER] BATCH … APPLY BATCH,
// as one statement, as the server runs it.
func (cassandraDriver) Split(script string) []string {
	var (
		out   []string
		batch []string
	)

	for _, stmt := range Split(script, DialectStandard) {
		words := strings.Fields(strings.ToUpper(codeOnly(stmt, DialectStandard)))

		switch {
		case batch == nil && len(words) >= 2 && words[0] == "BEGIN" && slices.Contains(words[1:min(3, len(words))], "BATCH"):
			batch = []string{stmt}
		case batch != nil:
			batch = append(batch, stmt)
		default:
			out = append(out, stmt)

			continue
		}

		if n := len(words); n >= 2 && words[n-2] == "APPLY" && words[n-1] == "BATCH" {
			out = append(out, strings.Join(batch, ";\n"))
			batch = nil
		}
	}

	// An unfinished batch goes as written, for the server to refuse.
	if batch != nil {
		out = append(out, strings.Join(batch, ";\n"))
	}

	return out
}

// IsBlock tells a batch, whose BEGIN opens no transaction.
func (cassandraDriver) IsBlock(stmt string) bool {
	words := strings.Fields(strings.ToUpper(codeOnly(stmt, DialectStandard)))

	return len(words) >= 2 && words[0] == "BEGIN" && slices.Contains(words[1:min(3, len(words))], "BATCH")
}

func (cassandraDriver) QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// systemKeyspaces hold the cluster's own tables.
var systemKeyspaces = map[string]bool{
	"system": true, "system_auth": true, "system_distributed": true, "system_schema": true, "system_traces": true,
	"system_views": true, "system_virtual_schema": true, "system_distributed_everywhere": true, "system_replicated_keys": true,
}

func (cassandraDriver) Schemas(ctx context.Context, db Querier, c *store.Connection) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT keyspace_name FROM system_schema.keyspaces`)
	if err != nil {
		return nil, err
	}

	list, err := scanStrings(rows)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(list))

	for _, k := range list {
		if !systemKeyspaces[k] {
			out = append(out, k)
		}
	}

	slices.Sort(out)

	// The connection's keyspace first, when it exists.
	if i := slices.Index(out, strings.TrimSpace(c.Database)); i > 0 {
		k := out[i]
		out = slices.Insert(slices.Delete(out, i, i+1), 0, k)
	}

	return out, nil
}

func (cassandraDriver) Objects(ctx context.Context, db Querier, schema string) ([]Object, error) {
	list := []Object{}

	for _, q := range []struct{ query, kind string }{
		{`SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?`, "table"},
		{`SELECT view_name FROM system_schema.views WHERE keyspace_name = ?`, "materialized_view"},
	} {
		rows, err := db.QueryContext(ctx, q.query, schema)
		if err != nil {
			return nil, err
		}

		names, err := scanStrings(rows)
		if err != nil {
			return nil, err
		}

		slices.Sort(names)

		for _, n := range names {
			list = append(list, Object{Name: n, Kind: q.kind})
		}
	}

	return list, nil
}

// columnOrder puts the partition key first, then the clustering columns,
// then the rest by name, as DESCRIBE writes them.
var columnOrder = map[string]int{"partition_key": 0, "clustering": 1, "static": 2, "regular": 3}

func (cassandraDriver) Columns(ctx context.Context, db Querier, schema, table string) ([]ColumnInfo, error) {
	rows, err := db.QueryContext(ctx, `SELECT column_name, type, kind, position FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ?`, schema, table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type col struct {
		info ColumnInfo
		kind string
		pos  int64
	}

	var cols []col

	for rows.Next() {
		var (
			c   col
			pos sql.NullInt64
		)

		if err := rows.Scan(&c.info.Name, &c.info.Type, &c.kind, &pos); err != nil {
			return nil, err
		}

		c.pos = pos.Int64
		c.info.PrimaryKey = c.kind == "partition_key" || c.kind == "clustering"
		c.info.Nullable = !c.info.PrimaryKey

		if c.kind == "partition_key" || c.kind == "clustering" || c.kind == "static" {
			c.info.Extra = strings.ReplaceAll(c.kind, "_", " ")
		}

		cols = append(cols, c)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	slices.SortStableFunc(cols, func(a, b col) int {
		if d := columnOrder[a.kind] - columnOrder[b.kind]; d != 0 {
			return d
		}

		if a.pos != b.pos {
			return int(a.pos - b.pos)
		}

		return strings.Compare(a.info.Name, b.info.Name)
	})

	out := make([]ColumnInfo, len(cols))
	for i, c := range cols {
		out[i] = c.info
	}

	return out, nil
}

// ////////////////////////////////////////////
// a database/sql driver over gocql, so the engine's pools, runs, exports
// and checks serve CQL as they serve SQL.

type cqlConnector struct {
	cluster *gocql.ClusterConfig

	mu      sync.Mutex
	session *gocql.Session
}

// Connect hands out the one session of the cluster: a gocql session is a
// pool of its own, safe to share.
func (c *cqlConnector) Connect(context.Context) (driver.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.session == nil || c.session.Closed() {
		s, err := c.cluster.CreateSession()
		if err != nil {
			return nil, err
		}

		c.session = s
	}

	return &cqlConn{session: c.session}, nil
}

func (c *cqlConnector) Driver() driver.Driver { return cqlSQLDriver{} }

// Close ends the session when the pool closes.
func (c *cqlConnector) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.session != nil {
		c.session.Close()
	}

	return nil
}

type cqlSQLDriver struct{}

func (cqlSQLDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("open cassandra through its connector")
}

type cqlConn struct {
	session *gocql.Session
}

func (c *cqlConn) Prepare(query string) (driver.Stmt, error) {
	return &cqlStmt{conn: c, query: query}, nil
}

func (c *cqlConn) Close() error { return nil }

func (c *cqlConn) Begin() (driver.Tx, error) {
	return nil, errors.New("cassandra has no transactions")
}

func (c *cqlConn) IsValid() bool { return !c.session.Closed() }

func (c *cqlConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.session.Query(query, values(args)...).ExecContext(ctx); err != nil {
		return nil, err
	}

	return driver.RowsAffected(0), nil
}

func (c *cqlConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	iter := c.session.Query(query, values(args)...).PageSize(1000).IterContext(ctx)

	cols := iter.Columns()
	if len(cols) == 0 {
		// A statement without rows, such as an INSERT given to the query
		// path, or an error.
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}

	return &cqlRows{iter: iter, cols: cols}, nil
}

func values(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a.Value
	}

	return out
}

type cqlStmt struct {
	conn  *cqlConn
	query string
}

func (s *cqlStmt) Close() error  { return nil }
func (s *cqlStmt) NumInput() int { return -1 }

func (s *cqlStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.conn.ExecContext(context.Background(), s.query, named(args))
}

func (s *cqlStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.QueryContext(context.Background(), s.query, named(args))
}

func named(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, a := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
	}

	return out
}

type cqlRows struct {
	iter *gocql.Iter
	cols []gocql.ColumnInfo
	dest []any
}

func (r *cqlRows) Columns() []string {
	names := make([]string, len(r.cols))
	for i, c := range r.cols {
		names[i] = c.Name
	}

	return names
}

// ColumnTypeDatabaseTypeName is the column's CQL type, such as
// map<text, int>.
func (r *cqlRows) ColumnTypeDatabaseTypeName(i int) string {
	return cqlTypeName(r.cols[i].TypeInfo)
}

func (r *cqlRows) Close() error {
	return r.iter.Close()
}

func (r *cqlRows) Next(dest []driver.Value) error {
	// Each column scans into a pointer to a pointer, which a null leaves
	// nil: scanning into the value itself would show a null as "" or 0. A
	// tuple scans into one target per element.
	if r.dest == nil {
		for _, c := range r.cols {
			if tt, ok := c.TypeInfo.(gocql.TupleTypeInfo); ok {
				for _, e := range tt.Elems {
					r.dest = append(r.dest, nullable(e))
				}

				continue
			}

			r.dest = append(r.dest, nullable(c.TypeInfo))
		}
	}

	if !r.iter.Scan(r.dest...) {
		if err := r.iter.Close(); err != nil {
			return err
		}

		return io.EOF
	}

	i := 0

	for n, c := range r.cols {
		tt, ok := c.TypeInfo.(gocql.TupleTypeInfo)
		if !ok {
			dest[n] = cqlValue(c.TypeInfo, deref(r.dest[i]))
			i++

			continue
		}

		elems := make([]any, len(tt.Elems))
		null := true

		for j := range tt.Elems {
			v := deref(r.dest[i+j])
			if v != nil {
				null = false
			}

			elems[j] = jsonable(v)
		}

		i += len(tt.Elems)

		if null {
			dest[n] = nil

			continue
		}

		b, _ := json.Marshal(elems)
		dest[n] = string(b)
	}

	return nil
}

// nullable is a target for a value of t that a null leaves nil.
func nullable(t gocql.TypeInfo) any {
	return reflect.New(reflect.PointerTo(reflect.TypeOf(t.Zero()))).Interface()
}

// deref is the value a nullable target holds, or nil for a null.
func deref(p any) any {
	v := reflect.ValueOf(p).Elem()
	if v.IsNil() {
		return nil
	}

	return v.Elem().Interface()
}

// cqlValue turns a scanned value into one database/sql passes through:
// collections, tuples and user types as JSON text, UUIDs and addresses as
// text, a null as nil.
func cqlValue(t gocql.TypeInfo, v any) driver.Value {
	rv := reflect.ValueOf(v)

	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
	}

	switch x := v.(type) {
	case nil:
		return nil
	case string, bool, int64, float64, time.Time:
		return x
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case float32:
		return float64(x)
	case []byte:
		if t.Type() == gocql.TypeBlob {
			return "0x" + hex.EncodeToString(x)
		}

		return string(x)
	case gocql.UUID:
		return x.String()
	case net.IP:
		return x.String()
	case gocql.Duration:
		return fmt.Sprintf("%dmo%dd%dns", x.Months, x.Days, x.Nanoseconds)
	case time.Duration:
		return x.String()
	case fmt.Stringer:
		// big.Int, inf.Dec
		return x.String()
	}

	b, err := json.Marshal(jsonable(v))
	if err != nil {
		return fmt.Sprint(v)
	}

	return string(b)
}

// jsonable makes maps with non-string keys and nested UUIDs writable as
// JSON.
func jsonable(v any) any {
	switch x := v.(type) {
	case gocql.UUID:
		return x.String()
	case net.IP:
		return x.String()
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case fmt.Stringer:
		return x.String()
	}

	rv := reflect.ValueOf(v)

	switch rv.Kind() {
	case reflect.Map:
		out := make(map[string]any, rv.Len())

		it := rv.MapRange()
		for it.Next() {
			out[fmt.Sprint(jsonable(it.Key().Interface()))] = jsonable(it.Value().Interface())
		}

		return out
	case reflect.Slice, reflect.Array:
		out := make([]any, rv.Len())
		for i := range out {
			out[i] = jsonable(rv.Index(i).Interface())
		}

		return out
	case reflect.Pointer:
		if rv.IsNil() {
			return nil
		}

		return jsonable(rv.Elem().Interface())
	}

	return v
}

var cqlTypeNames = map[gocql.Type]string{
	gocql.TypeAscii: "ascii", gocql.TypeBigInt: "bigint", gocql.TypeBlob: "blob", gocql.TypeBoolean: "boolean",
	gocql.TypeCounter: "counter", gocql.TypeDecimal: "decimal", gocql.TypeDouble: "double", gocql.TypeFloat: "float",
	gocql.TypeInt: "int", gocql.TypeText: "text", gocql.TypeTimestamp: "timestamp", gocql.TypeUUID: "uuid",
	gocql.TypeVarchar: "text", gocql.TypeVarint: "varint", gocql.TypeTimeUUID: "timeuuid", gocql.TypeInet: "inet",
	gocql.TypeDate: "date", gocql.TypeTime: "time", gocql.TypeSmallInt: "smallint", gocql.TypeTinyInt: "tinyint",
	gocql.TypeDuration: "duration",
}

func cqlTypeName(t gocql.TypeInfo) string {
	switch x := t.(type) {
	case gocql.CollectionType:
		switch x.Type() {
		case gocql.TypeMap:
			return "map<" + cqlTypeName(x.Key) + ", " + cqlTypeName(x.Elem) + ">"
		case gocql.TypeSet:
			return "set<" + cqlTypeName(x.Elem) + ">"
		default:
			return "list<" + cqlTypeName(x.Elem) + ">"
		}
	case gocql.TupleTypeInfo:
		parts := make([]string, len(x.Elems))
		for i, e := range x.Elems {
			parts[i] = cqlTypeName(e)
		}

		return "tuple<" + strings.Join(parts, ", ") + ">"
	case gocql.UDTTypeInfo:
		return x.Name
	case gocql.VectorType:
		return "vector<" + cqlTypeName(x.SubType) + ", " + strconv.Itoa(x.Dimensions) + ">"
	}

	if n, ok := cqlTypeNames[t.Type()]; ok {
		return n
	}

	return "custom"
}
