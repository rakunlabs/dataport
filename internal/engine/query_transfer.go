package engine

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

type QueryTransferRequest struct {
	SQL    string
	Args   []any
	Target notebook.Transfer
	// Given transfers Rows, values of Columns, instead of a query's; there is
	// no source connection then. Their values are plain ones, which are
	// turned into the types of the target columns.
	Given   bool
	Columns []string
	Rows    [][]any
	// SourceTimeout limits the source query, Timeout the target session.
	SourceTimeout time.Duration
	Timeout       time.Duration
}
type QueryTransferResult struct {
	Inserted   int64 `json:"inserted"`
	Skipped    int64 `json:"skipped"`
	DurationMS int64 `json:"duration_ms"`
	// SkippedRows holds the first skipped rows with their errors.
	SkippedRows []SkippedRow `json:"skipped_rows,omitempty"`
}

// SkippedRow is a row a transfer skipped and the error its insert gave.
type SkippedRow struct {
	Error  string `json:"error"`
	Values []any  `json:"values"`
}

// maxSkippedRows is how many skipped rows a transfer reports.
const maxSkippedRows = 100

// QueryRows runs the source query of a query transfer and calls fn with
// the target columns; rows hands out the mapped rows one by one. It runs on
// this instance or, in a cluster, on the replica holding the source pool.
type QueryRows func(ctx context.Context, fn func(ctx context.Context, targets []string, rows func(RowFunc) error) error) error

// QueryTransfer streams a read-only SELECT to an existing target table using
// bound inserts. The destination is one transaction. No distributed atomicity
// is claimed. Separate pools/connections are needed even on the same DB.
func (m *Manager) QueryTransfer(ctx context.Context, src *store.Connection, srcPassword string, dst *store.Connection, dstPassword string, req QueryTransferRequest) (*QueryTransferResult, error) {
	return m.QueryTransferFrom(ctx, src, m.QuerySource(src, srcPassword, req), dst, dstPassword, req)
}

// StreamQuery runs one read-only query and calls fn with every row as it is
// read; an error of fn ends the query.
func (m *Manager) StreamQuery(ctx context.Context, c *store.Connection, password string, req QueryTransferRequest, fn func(columns []string, row []any) error) error {
	return EachRow(ctx, m.QuerySource(c, password, req), fn)
}

// EachRow calls fn with every row of a source.
func EachRow(ctx context.Context, source QueryRows, fn func(columns []string, row []any) error) error {
	return source(ctx, func(_ context.Context, columns []string, rows func(RowFunc) error) error {
		return rows(func(row []any) error { return fn(columns, row) })
	})
}

// QuerySource reads the source query of req from c on this instance.
func (m *Manager) QuerySource(src *store.Connection, srcPassword string, req QueryTransferRequest) QueryRows {
	if req.Given {
		return givenRows(req)
	}
	return func(ctx context.Context, fn func(ctx context.Context, targets []string, rows func(RowFunc) error) error) error {
		sd, err := DriverFor(src)
		if err != nil {
			return err
		}
		stmts, err := Validate(sd, req.SQL, true)
		if err != nil {
			return err
		}
		if len(stmts) != 1 || !returnsRows(stmts[0], FirstKeyword(stmts[0], sd.Dialect())) {
			return errors.New("transfer source must be one read-only query")
		}
		return m.Session(ctx, src, srcPassword, req.SourceTimeout, func(ctx context.Context, sd Driver, source *sql.Conn) error {
			if cp, ok := sd.(ContextPreparer); ok {
				ctx = cp.PrepareContext(ctx, req.SourceTimeout, true)
			}
			var reader Runner = source
			if useTransaction(sd, true) {
				tx, err := beginTx(ctx, sd, source, true)
				if err != nil {
					return err
				}
				defer tx.Rollback() //nolint:errcheck
				reader = tx
			}
			if err := sd.Prepare(ctx, reader, req.SourceTimeout); err != nil {
				return err
			}
			rows, err := reader.QueryContext(ctx, stmts[0], req.Args...)
			if err != nil {
				return err
			}
			defer rows.Close() //nolint:errcheck
			columns, err := rows.Columns()
			if err != nil {
				return err
			}
			// Values go over as a table transfer sends them: text columns as
			// text, binary ones as bytes, driver types converted.
			colTypes, err := rows.ColumnTypes()
			if err != nil {
				return err
			}
			types := make([]string, len(colTypes))
			for i, t := range colTypes {
				types[i] = columnTypeName(t)
			}
			convert := converterFor(sd)
			plan, err := planMappings(req.Target, columns)
			if err != nil {
				return err
			}
			mappings, indexes, transforms := plan.mappings, plan.indexes, plan.transforms
			return fn(ctx, plan.targets, func(f RowFunc) error {
				values, pointers := make([]any, len(columns)), make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				for rows.Next() {
					if err := ctx.Err(); err != nil {
						return err
					}
					if err := rows.Scan(pointers...); err != nil {
						return err
					}
					row := make([]any, len(mappings))
					for i, mapping := range mappings {
						// A mapping that decodes the bytes itself gets them as read.
						j := indexes[i]
						v := values[j]
						if mapping.Encoding == "" {
							v = sourceValue(types[j], convert, v)
						}
						v, err := mapTransferValue(v, mapping, transforms[i])
						if err != nil {
							return fmt.Errorf("column %s: %w", mapping.Source, err)
						}
						row[i] = v
					}
					if err := f(row); err != nil {
						return err
					}
				}
				return rows.Err()
			})
		})
	}
}

// QueryTransferFrom is QueryTransfer reading the rows from source.
func (m *Manager) QueryTransferFrom(ctx context.Context, src *store.Connection, source QueryRows, dst *store.Connection, dstPassword string, req QueryTransferRequest) (*QueryTransferResult, error) {
	if dst.ReadOnly {
		return nil, ErrReadOnly
	}
	// Within one connection the source holds a pooled session while the
	// target opens a second one; a pool of one would wait forever.
	if src != nil && src.ID == dst.ID && poolKey(src) == poolKey(dst) && m.Limits(dst).MaxOpen < 2 {
		return nil, errors.New("a transfer within one connection needs a pool of at least 2 connections")
	}
	start := time.Now()
	out := &QueryTransferResult{}
	err := source(ctx, func(ctx context.Context, targets []string, rows func(RowFunc) error) error {
		return m.Session(ctx, dst, dstPassword, req.Timeout, func(ctx context.Context, td Driver, target *sql.Conn) error {
			if !transactional(td) || !useTransaction(td, false) {
				return errors.New("query transfer requires a transactional target")
			}
			// A file database takes one writer and lets no commit pass a
			// reader of its own, so it cannot read and write itself.
			if src != nil && src.ID == dst.ID && (td.Type() == "sqlite" || td.Type() == "duckdb") {
				return errors.New("a transfer within one SQLite or DuckDB database cannot read and write at once; use INSERT … SELECT in a write cell")
			}
			// Savepoint syntax is deliberately restricted to tested dialects.
			skips := req.Target.Skips()
			if skips && !savepoints[td.Type()] {
				return errors.New("skipping failed rows is supported on PostgreSQL, MySQL, MariaDB and SQLite targets")
			}
			var convert []func(any) any
			if req.Given {
				convert = givenConverters(ctx, td, target, req.Target, targets)
			}
			return inTransaction(ctx, td, target, req.Timeout, func(run Runner) error {
				if req.Target.Wipe {
					if _, err := run.ExecContext(ctx, "DELETE FROM "+qualify(td, req.Target.Schema, req.Target.Table)); err != nil {
						return err
					}
				}
				ins := NewInserter(ctx, td, run, req.Target.Schema, req.Target.Table, targets)
				ins.perStmt = min(ins.perStmt, max(1, req.Target.Batch))
				batch := make([][]any, 0, ins.perStmt)
				insert := func(values [][]any) error { ins.batch = values; return ins.Flush() }
				attempt := func(values [][]any) (error, error) {
					if !skips {
						return insert(values), nil
					}
					if _, err := run.ExecContext(ctx, "SAVEPOINT dataport_transfer"); err != nil {
						return nil, err
					}
					err := insert(values)
					if err != nil {
						if _, control := run.ExecContext(ctx, "ROLLBACK TO SAVEPOINT dataport_transfer"); control != nil {
							return err, control
						}
					}
					_, control := run.ExecContext(ctx, "RELEASE SAVEPOINT dataport_transfer")
					return err, control
				}
				flush := func() error {
					if len(batch) == 0 {
						return nil
					}
					err, control := attempt(batch)
					if control != nil {
						return control
					}
					if err == nil {
						out.Inserted += int64(len(batch))
						batch = batch[:0]
						return nil
					}
					// A failed batch is tried row by row, so one rejected row
					// does not discard its valid neighbours.
					if !req.Target.SkipsError(err) || insertControl(err) {
						return err
					}
					for _, row := range batch {
						err, control := attempt([][]any{row})
						if control != nil {
							return control
						}
						if err == nil {
							out.Inserted++
							continue
						}
						if !req.Target.SkipsError(err) || insertControl(err) {
							return err
						}
						out.Skipped++
						if len(out.SkippedRows) < maxSkippedRows {
							out.SkippedRows = append(out.SkippedRows, SkippedRow{Error: err.Error(), Values: skippedValues(row)})
						}
						if req.Target.MaxSkipped > 0 && out.Skipped > int64(req.Target.MaxSkipped) {
							return fmt.Errorf("more than %d rows were skipped; the last error: %w", req.Target.MaxSkipped, err)
						}
					}
					batch = batch[:0]
					return nil
				}
				if err := rows(func(row []any) error {
					for i, f := range convert {
						row[i] = f(row[i])
					}
					batch = append(batch, row)
					if len(batch) >= ins.perStmt {
						return flush()
					}
					return nil
				}); err != nil {
					return err
				}
				return flush()
			})
		})
	})
	out.DurationMS = time.Since(start).Milliseconds()
	if err != nil {
		out.Inserted = 0
	}
	return out, err
}

// savepoints lists the targets whose savepoints let a transfer skip a
// failed row and go on in the same transaction.
var savepoints = map[string]bool{"postgres": true, "mysql": true, "mariadb": true, "sqlite": true}

// insertControl reports an insert error that must stop the transfer even
// when every row error is skipped: the session, not the row, failed.
func insertControl(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, sql.ErrTxDone) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{"permission denied", "access denied", "connection reset", "broken pipe", "bad connection", "does not exist", "doesn't exist", "no such table", "no such column", "unknown column", "current transaction is aborted"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// skippedValues copies a skipped row for the report as plain values, so
// it travels between replicas and to the browser unchanged; long values
// are cut.
func skippedValues(row []any) []any {
	out := make([]any, len(row))
	for i, v := range row {
		switch x := v.(type) {
		case nil, bool, int64, float64:
			out[i] = x
		case int:
			out[i] = int64(x)
		case int32:
			out[i] = int64(x)
		case float32:
			out[i] = float64(x)
		case []byte:
			out[i] = fmt.Sprintf("<%d bytes>", len(x))
		case time.Time:
			out[i] = x.Format(time.RFC3339Nano)
		default:
			s := fmt.Sprint(x)
			if len(s) > 200 {
				s = s[:200] + "…"
			}
			out[i] = s
		}
	}
	return out
}

// transferMappings resolves the mappings of a transfer against the source
// columns: without mappings every column copies under its own name, and
// with KeepUnmapped the unmapped columns are added in source order. A
// source column may feed several targets; a target is written only once.
func transferMappings(t notebook.Transfer, columns []string) ([]notebook.Mapping, error) {
	mappings := t.Mappings
	if t.KeepUnmapped && len(mappings) > 0 {
		bySource := map[string][]notebook.Mapping{}
		for _, mapping := range mappings {
			bySource[mapping.Source] = append(bySource[mapping.Source], mapping)
		}
		mappings = nil
		for _, col := range columns {
			mapped, ok := bySource[col]
			if !ok {
				mapped = []notebook.Mapping{{Source: col, Target: col, Nullable: true}}
			}
			mappings = append(mappings, mapped...)
			delete(bySource, col)
		}
		for source := range bySource {
			return nil, errors.New("source column not found: " + source)
		}
	}
	if len(mappings) == 0 {
		for _, name := range columns {
			mappings = append(mappings, notebook.Mapping{Source: name, Target: name, Nullable: true})
		}
	}
	targets := make(map[string]bool, len(mappings))
	for _, mapping := range mappings {
		if targets[mapping.Target] {
			return nil, errors.New("target column " + mapping.Target + " is written twice; map or rename the source column")
		}
		targets[mapping.Target] = true
	}
	return mappings, nil
}

func mapTransferValue(v any, mapping notebook.Mapping, transform *template.Template) (any, error) {
	if v == nil {
		if mapping.Nullable {
			return nil, nil
		}
		return nil, errors.New("NULL is not allowed by this mapping")
	}
	if b, ok := v.([]byte); ok {
		if mapping.Encoding == "ISO-8859-1" {
			r := make([]rune, len(b))
			for i, c := range b {
				r[i] = rune(c)
			}
			v = string(r)
		} else if mapping.Type != "" || mapping.SourceType != "" || transform != nil {
			v = string(b)
		} else {
			return bytes.Clone(b), nil
		}
	}
	// The source type reads the value first, so a template sees a date as
	// a date and a number as a number.
	v, err := convertTransferValue(v, mapping.SourceType)
	if err != nil {
		return nil, fmt.Errorf("source %w", err)
	}
	if transform != nil {
		if len(fmt.Sprint(v)) > 1<<20 {
			return nil, errors.New("mapping input exceeds 1 MiB")
		}
		var b mappingBuffer
		if err := transform.Execute(&b, v); err != nil {
			return nil, err
		}
		v = b.String()
	}
	return convertTransferValue(v, mapping.Type)
}

// convertTransferValue turns a value into a string, an exact decimal
// number written as text or a date; an empty type keeps the value.
func convertTransferValue(v any, typ string) (any, error) {
	switch typ {
	case "string":
		if t, ok := v.(time.Time); ok {
			return t.Format(time.RFC3339Nano), nil
		}
		return fmt.Sprint(v), nil
	case "number":
		s := strings.TrimSpace(fmt.Sprint(v))
		if len(s) > 256 {
			return nil, errors.New("number is too long")
		}
		if !transferDecimal.MatchString(s) {
			return nil, errors.New("invalid decimal number")
		}
		return s, nil
	case "date":
		if _, ok := v.(time.Time); ok {
			return v, nil
		}
		s := strings.TrimSpace(fmt.Sprint(v))
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02", "02.01.2006"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t, nil
			}
		}
		return nil, errors.New("invalid date")
	}
	return v, nil
}

var transferDecimal = regexp.MustCompile(`^[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]{1,4})?$`)

type mappingBuffer struct{ bytes.Buffer }

func (b *mappingBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 1<<20 {
		return 0, errors.New("mapped value exceeds 1 MiB")
	}
	return b.Buffer.Write(p)
}

// mappingPlan says which source column feeds which target column, and how.
type mappingPlan struct {
	mappings   []notebook.Mapping
	indexes    []int
	transforms []*template.Template
	targets    []string
}

func planMappings(target notebook.Transfer, columns []string) (*mappingPlan, error) {
	mappings, err := transferMappings(target, columns)
	if err != nil {
		return nil, err
	}
	indexes, transforms, targets := make([]int, len(mappings)), make([]*template.Template, len(mappings)), make([]string, len(mappings))
	for i, mapping := range mappings {
		indexes[i] = -1
		for j, col := range columns {
			if col == mapping.Source {
				if indexes[i] != -1 {
					return nil, errors.New("ambiguous source column " + col)
				}
				indexes[i] = j
			}
		}
		if indexes[i] < 0 {
			return nil, errors.New("source column not found: " + mapping.Source)
		}
		targets[i] = mapping.Target
		if mapping.Template != "" {
			t, err := template.New("value").Funcs(notebook.TemplateFuncs()).Parse(mapping.Template)
			if err != nil {
				return nil, err
			}
			if len(t.Templates()) != 1 {
				return nil, errors.New("mapping templates cannot define templates")
			}
			if err := notebook.ValidateMappingTemplate(t.Tree.Root); err != nil { //nolint:staticcheck
				return nil, err
			}
			transforms[i] = t
		}
	}
	return &mappingPlan{mappings, indexes, transforms, targets}, nil
}

// givenRows is the source of a transfer whose rows come with the request.
func givenRows(req QueryTransferRequest) QueryRows {
	return func(ctx context.Context, fn func(ctx context.Context, targets []string, rows func(RowFunc) error) error) error {
		// No rows have no columns either; the target may still be emptied.
		if len(req.Rows) == 0 {
			return fn(ctx, nil, func(RowFunc) error { return nil })
		}
		plan, err := planMappings(req.Target, req.Columns)
		if err != nil {
			return err
		}
		return fn(ctx, plan.targets, func(f RowFunc) error {
			for n, values := range req.Rows {
				if err := ctx.Err(); err != nil {
					return err
				}
				row := make([]any, len(plan.mappings))
				for i, mapping := range plan.mappings {
					v := values[plan.indexes[i]]
					switch v.(type) {
					case map[string]any, []any:
						b, err := json.Marshal(v)
						if err != nil {
							return err
						}
						v = string(b)
					}
					if row[i], err = mapTransferValue(v, mapping, plan.transforms[i]); err != nil {
						return fmt.Errorf("row %d, column %s: %w", n+1, mapping.Source, err)
					}
				}
				if err := f(row); err != nil {
					return err
				}
			}
			return nil
		})
	}
}

// givenConverters turn the plain values of given rows into what the drivers
// bind to the target columns, whose types an empty read tells. Where that
// fails the values go as they are, and the insert reports what is wrong.
func givenConverters(ctx context.Context, d Driver, conn *sql.Conn, t notebook.Transfer, columns []string) []func(any) any {
	if len(columns) == 0 {
		return nil
	}
	quoted := make([]string, len(columns))
	for i, c := range columns {
		quoted[i] = d.QuoteIdent(c)
	}
	rows, err := conn.QueryContext(ctx, "SELECT "+strings.Join(quoted, ", ")+" FROM "+qualify(d, t.Schema, t.Table)+" WHERE 1 = 0")
	if err != nil {
		return nil
	}
	defer rows.Close() //nolint:errcheck
	types, err := rows.ColumnTypes()
	if err != nil || len(types) != len(columns) {
		return nil
	}
	out := make([]func(any) any, len(types))
	for i, ct := range types {
		out[i] = givenValue(d.Type(), columnTypeName(ct))
	}
	return out
}

func givenValue(dbType, colType string) func(any) any {
	convert := importValue(dbType, colType, false)
	name := strings.ToLower(strings.TrimSpace(typeArgs.ReplaceAllString(strings.ToLower(colType), "")))
	family := typeFamily(name)
	textual := name != "" && (family == "text" || family == "varchar" || family == "char" || family == "json")
	return func(v any) any {
		switch x := v.(type) {
		case string:
			// Empty text is not NULL here: a program has None for that.
			if x == "" {
				return x
			}
			if family == "binary" {
				// Bytes that are no text reach a program as \x and hex.
				if raw, ok := strings.CutPrefix(x, `\x`); ok {
					if b, err := hex.DecodeString(raw); err == nil {
						return b
					}
				}
				return []byte(x)
			}
		case time.Time:
			if textual {
				return x.Format(time.RFC3339Nano)
			}
		case bool, int64, float64:
			// Some drivers bind no number to a text column.
			if textual {
				b, _ := json.Marshal(x)
				return string(b)
			}
		}
		return convert(v)
	}
}
