package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// Connection tools from the tree's context menu: disconnect, the process
// list, users and privileges, export, import and transfer between
// connections. Each writes the query log like a run does.

// logEntry starts an entry of the query log: who ran what where, so far
// with success.
func logEntry(user *store.User, c *store.Connection, sql, source string) *store.QueryLog {
	return &store.QueryLog{
		UserID:         user.ID,
		Username:       user.Username,
		ConnectionID:   c.ID,
		ConnectionName: c.Name,
		Database:       c.Database,
		SQL:            sql,
		Status:         "ok",
		Source:         source,
	}
}

// failed records err on the entry with status, or as unreachable when the
// database could not be reached.
func failed(entry *store.QueryLog, status string, err error) {
	entry.Status, entry.Error = status, err.Error()

	var connErr *engine.ConnError
	if errors.As(err, &connErr) {
		entry.Status = "unreachable"
	}
}

// log writes an entry of the query log; failures are only logged.
func (s *Server) log(ctx context.Context, user *store.User, c *store.Connection, sql string, err error, rows, ms int64, source ...string) {
	entry := logEntry(user, c, sql, "web")
	entry.RowCount, entry.DurationMS = rows, ms

	if len(source) > 0 {
		entry.Source = source[0]
	}

	if err != nil {
		failed(entry, "error", err)
	}

	s.audit(ctx, entry)
}

// audit writes an entry of the query log; failures are only logged. The
// write outlives the request, so a cancelled run is still recorded.
func (s *Server) audit(ctx context.Context, entry *store.QueryLog) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := s.store.AddQueryLog(ctx, entry); err != nil {
		slog.Error("write query log", "error", err)
	}
}

// writable answers for grants that may not change data and production
// connections not yet confirmed. It returns false after writing a response.
func writable(w http.ResponseWriter, g *store.Grant, confirm bool, risk engine.Risk) bool {
	if g.ReadOnly {
		writeError(w, http.StatusForbidden, engine.ErrReadOnly.Error())

		return false
	}

	if g.Connection.Production && !confirm {
		writeConfirmationRequired(w, risk)

		return false
	}

	return true
}

// disconnect lets go of the sessions dataport holds on the connection.
func (s *Server) disconnect(w http.ResponseWriter, r *http.Request) {
	g, err := s.store.GetGrant(r.Context(), currentUser(r), r.PathValue("id"))
	if err != nil {
		writeGrantError(w, err, "connection not found")

		return
	}

	c := *g.Connection
	if c.UserCredentials {
		c.Owner = currentUser(r).ID
	}

	s.engine.Disconnect(r.Context(), &c)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) processes(w http.ResponseWriter, r *http.Request) {
	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	out, err := s.engine.Processes(r.Context(), g.Connection, password)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	// The account's name only; for own-account connections it is the
	// user's own.
	out.User = g.Connection.Username

	writeJSON(w, http.StatusOK, out)
}

func (s *Server) killProcess(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID        string `json:"id"`
		Terminate bool   `json:"terminate"`
		Confirm   bool   `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, password := s.grant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	start := time.Now()
	stmt, err := s.engine.KillProcess(r.Context(), g.Connection, password, req.ID, req.Terminate)

	if stmt != "" {
		s.log(r.Context(), currentUser(r), g.Connection, stmt, err, 0, time.Since(start).Milliseconds())
	}

	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) dbUsers(w http.ResponseWriter, r *http.Request) {
	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	list, err := s.engine.Users(r.Context(), g.Connection, password)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, list)
}

func (s *Server) dbGrants(w http.ResponseWriter, r *http.Request) {
	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	q := r.URL.Query()

	list, err := s.engine.Grants(r.Context(), g.Connection, password, q.Get("name"), q.Get("host"))
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, list)
}

// lazyWriter sends the download headers with the first byte, so an export
// that fails before writing anything can still answer with an error.
type lazyWriter struct {
	w       http.ResponseWriter
	headers func(h http.Header)
	started bool
}

func (l *lazyWriter) Write(p []byte) (int, error) {
	if !l.started {
		l.started = true
		l.headers(l.w.Header())
		l.w.WriteHeader(http.StatusOK)
	}

	return l.w.Write(p)
}

// export streams tables of a schema as CSV, JSON or SQL.
func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	req := engine.ExportRequest{
		Schema:    q.Get("schema"),
		Tables:    q["table"],
		Format:    q.Get("format"),
		Structure: q.Get("structure") == "1",
		Data:      q.Get("data") != "0",
	}

	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	req.Timeout = s.runTimeout(g.Connection, nil)

	what := fmt.Sprintf("-- export %s of %s: %s", req.Format, orAll(req.Schema), strings.Join(req.Tables, ", "))

	s.streamExport(w, r, exportRun{
		user: currentUser(r), grant: g, password: password, req: req, name: engine.ExportFileName(req), what: what, source: "web",
		fail: func(err error) { writeEngineError(w, r, err) },
	})
}

// exportTypes are the content types of export files.
var exportTypes = map[string]string{
	"csv": "text/csv; charset=utf-8", "json": "application/json", "ndjson": "application/x-ndjson",
	"sql": "application/sql; charset=utf-8", "zip": "application/zip",
}

// exportRun is one export to stream as a download.
type exportRun struct {
	user     *store.User
	grant    *store.Grant
	password string
	req      engine.ExportRequest
	// write replaces the SQL export of req, for databases that run none.
	write func(ctx context.Context, w io.Writer) (*engine.ExportStats, error)
	// name is the file name the download suggests; what the query log line.
	name, what, source string
	// fail answers an error before the first byte.
	fail func(err error)
	// gzip compresses the file on the way.
	gzip bool
}

// streamExport writes an export as a download and logs it. The headers go
// with the first byte, so an export that fails before writing anything
// still answers with an error; one that fails later is cut short, which
// the client sees as a failed download.
func (s *Server) streamExport(w http.ResponseWriter, r *http.Request, run exportRun) *engine.ExportStats {
	var zw *gzip.Writer

	lw := &lazyWriter{w: w, headers: func(h http.Header) {
		ext := strings.TrimPrefix(path.Ext(run.name), ".")

		h.Set("Content-Type", exportTypes[ext])
		h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": run.name}))
		h.Set("Cache-Control", "no-store")

		if run.gzip {
			h.Set("Content-Encoding", "gzip")
			h.Add("Vary", "Accept-Encoding")
		}
	}}
	var out io.Writer = lw

	if run.gzip {
		zw = gzip.NewWriter(lw)
		out = zw
	}

	if run.write == nil {
		run.write = func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
			return s.engine.Export(ctx, run.grant.Connection, run.password, run.req, w)
		}
	}

	start := time.Now()
	stats, err := run.write(r.Context(), out)

	if err == nil && zw != nil {
		err = zw.Close()
	}

	// A failed export is logged too, also when a replica that ran it could
	// not report how far it got.
	var rows int64
	if stats != nil {
		rows = stats.Rows
	}

	if stats != nil || err != nil {
		s.log(r.Context(), run.user, run.grant.Connection, run.what, err, rows, time.Since(start).Milliseconds(), run.source)
	}

	if err != nil {
		if !lw.started {
			run.fail(err)

			return stats
		}

		slog.Warn("export failed", "connection", run.grant.Connection.ID, "source", run.source, "error", err)
		panic(http.ErrAbortHandler)
	}

	if !lw.started {
		lw.Write(nil) //nolint:errcheck // An empty export still sends its headers.
	}

	return stats
}

// exportTicket is what a query export download carries, sealed, from the
// check that allowed it: the browser fetches the file with a plain link, so
// it needs no popup and never sits in the page.
type exportTicket struct {
	User       string `json:"u"`
	Connection string `json:"c"`
	SQL        string `json:"s"`
	Format     string `json:"f"`
	Name       string `json:"n"`
	Expires    int64  `json:"e"`
}

// exportTicketTTL is how long a checked export may take to start.
const exportTicketTTL = 2 * time.Minute

// checkExportQuery checks a query export and returns the ticket to
// download it with: the grant, one reading statement and a sign-in to the
// database, so the download does not fail on them.
func (s *Server) checkExportQuery(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SQL    string `json:"sql"`
		Format string `json:"format"`
		Name   string `json:"name"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	switch {
	case strings.TrimSpace(req.SQL) == "":
		writeError(w, http.StatusBadRequest, "sql is empty")

		return
	case len(req.SQL) > maxSQLLength:
		writeError(w, http.StatusRequestEntityTooLarge, "sql is too long")

		return
	case req.Format != "csv" && req.Format != "json":
		writeError(w, http.StatusBadRequest, "format must be csv or json")

		return
	}

	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	d, err := engine.DriverFor(g.Connection)
	if err == nil {
		_, err = engine.ExportableQuery(d, req.SQL)
	}

	if err == nil {
		_, err = s.engine.Schemas(r.Context(), g.Connection, password)
	}

	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	plain, _ := json.Marshal(exportTicket{
		User: currentUser(r).ID, Connection: g.Connection.ID, SQL: req.SQL, Format: req.Format, Name: req.Name,
		Expires: time.Now().Add(exportTicketTTL).Unix(),
	})

	ticket, err := s.cipher.Encrypt(string(plain))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "seal export ticket")

		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"ticket": ticket})
}

// exportQuery streams every row of the statement of a ticket as CSV or
// JSON. The grant is checked again: it may have changed since.
func (s *Server) exportQuery(w http.ResponseWriter, r *http.Request) {
	var tk exportTicket

	plain, err := s.cipher.Decrypt(r.URL.Query().Get("ticket"))
	if err != nil || json.Unmarshal([]byte(plain), &tk) != nil ||
		tk.User != currentUser(r).ID || tk.Connection != r.PathValue("id") || time.Now().Unix() > tk.Expires {
		writeError(w, http.StatusBadRequest, "the export link is invalid or expired; start the export again")

		return
	}

	g, password := s.grant(w, r)
	if g == nil {
		return
	}

	s.streamExport(w, r, exportRun{
		user: currentUser(r), grant: g, password: password,
		req:  engine.ExportRequest{Format: tk.Format, Query: tk.SQL, Timeout: s.runTimeout(g.Connection, nil)},
		name: safeName(tk.Name) + "." + tk.Format, what: fmt.Sprintf("-- export %s\n%s", tk.Format, engine.Redact(tk.SQL)), source: "web",
		fail: func(err error) { writeEngineError(w, r, err) },
	})
}

// safeName keeps letters, digits, dots and dashes of a file name.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if r == '.' || r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}

		return '_'
	}, strings.TrimSpace(name))

	name = strings.Trim(name, "._")
	if name == "" || len(name) > 100 {
		return "result"
	}

	return name
}

func orAll(schema string) string {
	if schema == "" {
		return "default schema"
	}

	return schema
}

// importRows adds one batch of rows from a file to a table.
func (s *Server) importRows(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Schema    string              `json:"schema"`
		Table     string              `json:"table"`
		Columns   []string            `json:"columns"`
		Rows      [][]any             `json:"rows"`
		Create    []engine.ColumnInfo `json:"create"`
		Truncate  bool                `json:"truncate"`
		EmptyNull bool                `json:"empty_null"`
		Confirm   bool                `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, password := s.grant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	res, err := s.engine.Import(r.Context(), g.Connection, password, engine.ImportRequest{
		Schema: req.Schema, Table: req.Table, Columns: req.Columns, Rows: req.Rows,
		Create: req.Create, Truncate: req.Truncate, EmptyNull: req.EmptyNull,
		Timeout: s.runTimeout(g.Connection, nil),
	})

	sql := "-- import into " + req.Table
	if res != nil && len(res.Statements) > 0 {
		sql = strings.Join(res.Statements, ";\n")
	}

	var rows, ms int64
	if res != nil {
		rows, ms = res.Inserted, res.DurationMS
	}

	s.log(r.Context(), currentUser(r), g.Connection, sql, err, rows, ms)

	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

// transfer copies tables to another connection, reporting progress as
// lines of JSON while it runs.
func (s *Server) transfer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Schema       string   `json:"schema"`
		Tables       []string `json:"tables"`
		TargetID     string   `json:"target_id"`
		TargetSchema string   `json:"target_schema"`
		Create       bool     `json:"create"`
		Truncate     bool     `json:"truncate"`
		Data         bool     `json:"data"`
		Confirm      bool     `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	src, srcPassword := s.grant(w, r)
	if src == nil {
		return
	}

	user := currentUser(r)

	dst, dstPassword, err := s.resolveGrant(r.Context(), user, req.TargetID)
	if err != nil {
		// The prompt for credentials would open on the source, so the target
		// only gets a message.
		var credErr *credentialsError
		if errors.As(err, &credErr) {
			writeError(w, http.StatusPreconditionRequired, "sign in to the target database first: "+credErr.msg)
		} else {
			writeGrantError(w, err, "target connection not found")
		}

		return
	}

	if !writable(w, dst, req.Confirm, engine.RiskWrite) {
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	enc := json.NewEncoder(w)

	var (
		mu     sync.Mutex
		rows   int64
		done   []string
		failed []string
	)

	send := func(v any) {
		mu.Lock()
		defer mu.Unlock()

		_ = enc.Encode(v)
		_ = rc.Flush()
	}

	start := time.Now()

	err = s.engine.Transfer(r.Context(), src.Connection, srcPassword, dst.Connection, dstPassword, engine.TransferRequest{
		Schema: req.Schema, Tables: req.Tables, TargetSchema: req.TargetSchema,
		Create: req.Create, Truncate: req.Truncate, Data: req.Data,
		Timeout: s.runTimeout(dst.Connection, nil),
	}, func(p engine.TransferProgress) {
		if p.Done {
			rows += p.Rows
			done = append(done, p.Table)
		}

		if p.Error != "" {
			failed = append(failed, p.Table+": "+p.Error)
		}

		send(p)
	})

	summary := fmt.Sprintf("-- transfer from %s (%s) to %s: %d tables copied", src.Connection.Name, orAll(req.Schema), orAll(req.TargetSchema), len(done))
	if len(done) > 0 {
		summary += "\n-- " + strings.Join(done, ", ")
	}

	logErr := err
	if logErr == nil && len(failed) > 0 {
		logErr = errors.New(strings.Join(failed, "; "))
	}

	s.log(r.Context(), user, dst.Connection, summary, logErr, rows, time.Since(start).Milliseconds())

	final := map[string]any{"finished": true, "rows": rows, "tables": len(done), "failed": len(failed)}
	if err != nil {
		final["error"] = err.Error()

		var connErr *engine.ConnError
		if errors.As(err, &connErr) && !user.IsAdmin() {
			final["error"] = "cannot reach the database, contact your administrator"
		}
	}

	send(final)
}
