package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// An MCP result goes to the model, not to a file, and is capped at a few
// hundred rows. dataport_export instead checks the export and hands out a
// link the agent fetches on the user's machine, e.g. with curl; the rows
// stream from the database into that download and are never stored.
//
// A link is a random key whose hash the store keeps with the export, so it
// opens once, on any replica, and only within a few minutes: one seen later
// in a proxy log is useless. Opening it checks the user, the token, the
// grant and the user's MCP policy again.

// mcpExportTTL is how long a download link stays valid.
const mcpExportTTL = 10 * time.Minute

// mcpExportPath is where download links are served, below the base path.
const mcpExportPath = "/mcp/export/"

type exportIn struct {
	connectionIn
	Format   string `json:"format" jsonschema:"csv, json (an array of objects), ndjson (one object a line) or, for SQL tables, sql (INSERT statements)"`
	Filename string `json:"filename,omitempty" jsonschema:"file name to save as, without a directory; the extension is added"`
	MaxRows  int64  `json:"max_rows,omitempty" jsonschema:"stop after this many rows, documents or keys; omit for all of them"`
	// Delivery is link (a one-time download link) or mcp (the file is kept
	// to be read back with dataport_export_read).
	Delivery string `json:"delivery,omitempty" jsonschema:"link (default): a one-time download link; mcp: read the file back in pieces with dataport_export_read over this connection, for when the link's address cannot be reached"`

	// SQL connections.
	SQL       string   `json:"sql,omitempty" jsonschema:"SQL connections: one reading statement whose rows to export; or give tables"`
	Schema    string   `json:"schema,omitempty" jsonschema:"SQL connections: schema of the tables; omit for the default schema"`
	Tables    []string `json:"tables,omitempty" jsonschema:"SQL connections: tables or views to export whole, instead of sql; several in csv, json or ndjson become a zip with a file each"`
	Structure bool     `json:"include_structure,omitempty" jsonschema:"sql format only: add the CREATE TABLE statements"`

	// Document connections.
	Database   string `json:"database,omitempty" jsonschema:"document connections: database of the collection; may be left out when the connection names one"`
	Collection string `json:"collection,omitempty" jsonschema:"document connections: the collection to export, with filter, projection and sort as for dataport_document_find, or a pipeline"`
	Filter     any    `json:"filter,omitempty" jsonschema:"document connections: query filter, as for dataport_document_find; omit for every document"`
	Projection any    `json:"projection,omitempty" jsonschema:"document connections: fields to export, such as {\"name\": 1}; also the CSV columns"`
	Sort       any    `json:"sort,omitempty" jsonschema:"document connections: sort object, such as {\"created\": -1}; not on DynamoDB"`
	Pipeline   []any  `json:"pipeline,omitempty" jsonschema:"MongoDB: an aggregation pipeline to export instead of a find; $out and $merge are refused"`
	Statement  string `json:"statement,omitempty" jsonschema:"DynamoDB: a PartiQL SELECT to export instead of a find"`

	// Key-value connections.
	DB      *int   `json:"db,omitempty" jsonschema:"key-value connections: database number; omit for the connection's own"`
	Pattern string `json:"pattern,omitempty" jsonschema:"key-value connections: glob of the keys, such as user:*; omit for every key. Each key is written with its type, ttl in milliseconds and whole value"`
	KeyType string `json:"key_type,omitempty" jsonschema:"key-value connections: keep only keys of this type: string, hash, list, set, zset or stream"`
}

type exportOut struct {
	Instance   string    `json:"instance,omitempty" jsonschema:"the dataport instance that made the link; only it serves the link"`
	Connection string    `json:"connection"`
	Format     string    `json:"format"`
	Filename   string    `json:"filename"`
	URL        string    `json:"url,omitempty"`
	Method     string    `json:"method,omitempty"`
	Command    string    `json:"command,omitempty"`
	ExportID   string    `json:"export_id,omitempty" jsonschema:"with delivery mcp: pass to dataport_export_read"`
	ExpiresAt  time.Time `json:"expires_at"`
	// MaxRows is the most rows the file holds; 0 is every row.
	MaxRows int64  `json:"max_rows,omitempty"`
	Note    string `json:"note"`
}

// mcpExportRequest is what a download link runs, kept in the store.
type mcpExportRequest struct {
	// Kind is the connection's kind when the link was made: sql, document
	// or keyvalue.
	Kind      string   `json:"kind,omitempty"`
	SQL       string   `json:"sql,omitempty"`
	Schema    string   `json:"schema,omitempty"`
	Tables    []string `json:"tables,omitempty"`
	Format    string   `json:"format"`
	Structure bool     `json:"structure,omitempty"`
	Filename  string   `json:"filename"`
	MaxRows   int64    `json:"max_rows,omitempty"`

	Docs *datastore.ExportDocuments `json:"docs,omitempty"`
	Keys *datastore.ExportKeys      `json:"keys,omitempty"`
}

func (s *Server) registerExportTool(server *mcp.Server) {
	closed := false

	mcp.AddTool(server, &mcp.Tool{
		Name: mcpToolPrefix + "export",
		Annotations: &mcp.ToolAnnotations{
			Title: "Export rows to a file", ReadOnlyHint: true, OpenWorldHint: &closed,
		},
		Description: "Export data to a file on the user's machine, as CSV, JSON or NDJSON. On SQL connections: every row of one reading " +
			"statement, or whole tables, also as SQL INSERT statements. On document connections: every document of a collection a filter " +
			"or a MongoDB pipeline matches, or of a DynamoDB SELECT. On key-value connections: every key a pattern matches, with its value. " +
			"Use it when the user wants a result saved or the full data rather than a look at it; it has no row cap, unlike the reading " +
			"tools. It returns a one-time link and a curl command that downloads the file; the data never passes through the conversation. " +
			"Where that link cannot be reached, as in a sandbox, use delivery mcp and read the file in pieces with " + mcpToolPrefix + "export_read.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in exportIn) (*mcp.CallToolResult, exportOut, error) {
		return s.mcpExport(ctx, req, in)
	})
}

func (s *Server) mcpExport(ctx context.Context, req *mcp.CallToolRequest, in exportIn) (*mcp.CallToolResult, exportOut, error) {
	cfg := s.mcpCfg()
	if !cfg.ExportEnabled {
		return nil, exportOut{}, errors.New("an administrator turned exports for agents off")
	}

	in.Format = strings.ToLower(strings.TrimSpace(in.Format))
	in.SQL = strings.TrimSpace(in.SQL)
	in.Delivery = strings.ToLower(cmpOr(strings.TrimSpace(in.Delivery), "link"))

	switch {
	case in.Delivery != "link" && in.Delivery != "mcp":
		return nil, exportOut{}, errors.New("delivery must be link or mcp")
	case in.Format != "csv" && in.Format != "json" && in.Format != "ndjson" && in.Format != "sql":
		return nil, exportOut{}, errors.New("format must be csv, json, ndjson or sql")
	case in.MaxRows < 0:
		return nil, exportOut{}, errors.New("max_rows cannot be negative")
	}

	g, password, caller, err := s.mcpGrant(ctx, req, in.Connection)
	if err != nil {
		return nil, exportOut{}, err
	}

	if caller.base == "" && in.Delivery == "link" {
		return nil, exportOut{}, errors.New("download links need the HTTP endpoint; use delivery mcp")
	}

	x := mcpExportRequest{Kind: engine.KindOf(g.Connection.DBType), Format: in.Format, MaxRows: exportLimit(in.MaxRows, cfg.ExportMaxRows)}

	if x.Kind != engine.KindSQL && in.Format == "sql" {
		return nil, exportOut{}, errors.New("this connection runs no SQL: export as csv, json or ndjson")
	}

	// Check now what the download would fail on, so the model hears why
	// instead of a curl error.
	switch x.Kind {
	case engine.KindSQL:
		err = s.checkSQLExport(ctx, g, password, in, &x)
	case engine.KindDocument:
		err = s.checkDocumentExport(ctx, req, g, password, in, &x)
	case engine.KindKeyValue:
		err = s.checkKeyValueExport(ctx, g, password, in, &x)
	default:
		err = fmt.Errorf("connection %q cannot be exported; %s", g.Connection.Name, toolsFor(g.Connection.DBType))
	}

	if err != nil {
		return nil, exportOut{}, err
	}

	x.Filename = exportFilename(in.Filename, x)

	if in.Delivery == "mcp" {
		e, err := s.startExportForRead(ctx, caller, g, password, x)
		if err != nil {
			return nil, exportOut{}, err
		}

		slog.InfoContext(ctx, "mcp export for read", "user", caller.user.Username, "connection", g.Connection.Name, "kind", x.Kind, "format", x.Format)

		return nil, exportOut{
			Instance: instanceName(caller.base), Connection: g.Connection.Name, Format: x.Format, Filename: x.Filename,
			ExportID: e.ID, ExpiresAt: time.UnixMilli(e.ExpiresAt).UTC(), MaxRows: x.MaxRows,
			Note: "The export runs now. Read the file with " + mcpToolPrefix + "export_read from offset 0, then from next_offset until eof; " +
				"decode data from base64 and append the pieces in order. While status is running, read again shortly. " +
				"The file is kept until expires_at.",
		}, nil
	}

	link, expires, err := s.createMCPDownload(ctx, caller, g, x)
	if err != nil {
		return nil, exportOut{}, err
	}

	partial := shellQuote(x.Filename + ".part")

	out := exportOut{
		Instance:   instanceName(caller.base),
		Connection: g.Connection.Name,
		Format:     x.Format,
		Filename:   x.Filename,
		URL:        link,
		Method:     http.MethodGet,
		Command:    "curl -sS --fail-with-body --compressed -o " + partial + " " + shellQuote(link) + " && mv " + partial + " " + shellQuote(x.Filename),
		ExpiresAt:  expires,
		MaxRows:    x.MaxRows,
		Note: "Run the command on the user's machine, in the directory they want the file in; the file is complete once it has its name. " +
			"If curl fails, delete " + x.Filename + ".part; when it failed at once, that file holds the reason. " +
			"If you cannot run commands, give the user the link to open in their browser and do not open it yourself. " +
			"If the link's address cannot be reached from where you run, export again with delivery mcp and read the file with " + mcpToolPrefix + "export_read. " +
			"The link works once and expires at expires_at: it is a secret until then, so do not post it anywhere else. " +
			"For another try, call " + mcpToolPrefix + "export again.",
	}

	slog.InfoContext(ctx, "mcp export link", "user", caller.user.Username, "connection", g.Connection.Name, "kind", x.Kind, "format", x.Format)

	return nil, out, nil
}

func (s *Server) checkSQLExport(ctx context.Context, g *store.Grant, password string, in exportIn, x *mcpExportRequest) error {
	switch {
	case (in.SQL == "") == (len(in.Tables) == 0):
		return errors.New("give either sql or tables")
	case in.SQL != "" && in.Format == "sql":
		return errors.New("a query exports as csv, json or ndjson; sql is for tables")
	case len(in.SQL) > maxSQLLength:
		return errors.New("sql is too long")
	case in.Collection != "" || in.Pattern != "":
		return errors.New("collection and pattern are for document and key-value connections; give sql or tables")
	}

	d, err := engine.DriverFor(g.Connection)
	if err != nil {
		return err
	}

	x.SQL, x.Structure = in.SQL, in.Structure

	if in.SQL == "" {
		x.Schema, x.Tables, err = s.exportTables(ctx, g, password, in.Schema, in.Tables)

		return err
	}

	if _, err := engine.ExportableQuery(d, in.SQL); err != nil {
		return err
	}

	if _, err := s.engine.Schemas(ctx, g.Connection, password); err != nil {
		return mcpEngineError(err)
	}

	return nil
}

func (s *Server) checkDocumentExport(ctx context.Context, req *mcp.CallToolRequest, g *store.Grant, password string, in exportIn, x *mcpExportRequest) error {
	if in.SQL != "" || len(in.Tables) > 0 {
		return fmt.Errorf("connection %q runs no SQL: give a collection, with a filter or a pipeline, or on DynamoDB a statement", g.Connection.Name)
	}

	// Filters and pipelines are read as sent, so numbers keep their type.
	args := rawArgs(req)
	docs := &datastore.ExportDocuments{
		Ref:    datastore.DocRef{Database: in.Database, Collection: in.Collection},
		Filter: rawArg(args, "filter"), Projection: rawArg(args, "projection"), Sort: rawArg(args, "sort"),
		Pipeline: rawArg(args, "pipeline"), Statement: strings.TrimSpace(in.Statement),
	}

	if err := datastore.CheckExportDocuments(docs); err != nil {
		return err
	}

	d, err := s.documentStore(g, password)
	if err != nil {
		return mcpEngineError(err)
	}
	defer d.Close()

	if _, ok := d.(datastore.DocumentExporter); !ok {
		return fmt.Errorf("connection %q cannot be exported", g.Connection.Name)
	}

	// Databases with a statement language (DynamoDB) have no pipelines and
	// do not sort; the others run no statements.
	_, statements := d.(datastore.StatementStore)

	switch {
	case docs.Statement != "" && !statements:
		return fmt.Errorf("connection %q runs no statements; give a filter or a pipeline", g.Connection.Name)
	case docs.Pipeline != nil && statements:
		return fmt.Errorf("connection %q has no aggregation pipelines; give a filter or a SELECT statement", g.Connection.Name)
	case docs.Sort != nil && statements:
		return fmt.Errorf("connection %q returns items in key order and does not sort", g.Connection.Name)
	}

	// Reaching the database now tells a refused sign-in before the link.
	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	if err := d.Ping(ctx); err != nil {
		return mcpEngineError(err)
	}

	x.Docs = docs

	return nil
}

func (s *Server) checkKeyValueExport(ctx context.Context, g *store.Grant, password string, in exportIn, x *mcpExportRequest) error {
	if in.SQL != "" || len(in.Tables) > 0 || in.Collection != "" {
		return fmt.Errorf("connection %q is a key-value database: give a pattern of keys, or none for every key", g.Connection.Name)
	}

	db, err := kvDB(g.Connection, "")
	if err != nil {
		return err
	}

	if in.DB != nil {
		if db, err = kvDB(g.Connection, strconv.Itoa(*in.DB)); err != nil {
			return err
		}
	}

	keys := &datastore.ExportKeys{DB: db, Pattern: in.Pattern, Type: in.KeyType}
	if err := datastore.CheckExportKeys(keys); err != nil {
		return err
	}

	k, err := s.keyValueStore(g, password)
	if err != nil {
		return mcpEngineError(err)
	}

	if _, ok := k.(datastore.KeyValueExporter); !ok {
		return fmt.Errorf("connection %q cannot be exported", g.Connection.Name)
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	if err := k.Ping(ctx); err != nil {
		return mcpEngineError(err)
	}

	x.Keys = keys

	return nil
}

// exportLimit is the row limit of an export: the one asked for, within the
// server's cap. 0 is no limit.
func exportLimit(asked int64, capped int) int64 {
	limit := int64(capped)
	if asked > 0 && (limit <= 0 || asked < limit) {
		limit = asked
	}

	return limit
}

// exportTables resolves the schema and checks the tables exist, using their
// real names when the model got the case wrong.
func (s *Server) exportTables(ctx context.Context, g *store.Grant, password, schema string, tables []string) (string, []string, error) {
	schema, err := s.mcpSchema(ctx, g, password, schema)
	if err != nil {
		return "", nil, err
	}

	objects, err := s.engine.Objects(ctx, g.Connection, password, schema)
	if err != nil {
		return "", nil, mcpEngineError(err)
	}

	exact := make(map[string]bool, len(objects))
	folded := make(map[string]string, len(objects))

	for _, o := range objects {
		exact[o.Name] = true
		folded[strings.ToLower(o.Name)] = o.Name
	}

	out := make([]string, 0, len(tables))
	seen := map[string]bool{}

	var missing []string

	for _, t := range tables {
		name := t
		if !exact[name] {
			name = folded[strings.ToLower(strings.TrimSpace(t))]
		}

		switch {
		case name == "":
			missing = append(missing, t)
		case !seen[name]:
			seen[name] = true
			out = append(out, name)
		}
	}

	if len(missing) > 0 {
		return "", nil, fmt.Errorf("no table %s in schema %s; call %slist_tables", strings.Join(missing, ", "), schema, mcpToolPrefix)
	}

	return schema, out, nil
}

// exportFilename is the file name to save as: the one asked for without a
// directory, with the extension of the format.
func exportFilename(asked string, x mcpExportRequest) string {
	if asked == "" {
		switch {
		case x.Docs != nil && x.Docs.Ref.Collection != "":
			asked = x.Docs.Ref.Collection
		case x.Keys != nil:
			asked = "keys"
		}
	}

	ext := "." + x.Format
	if x.Format != "sql" && len(x.Tables) > 1 {
		ext = ".zip"
	}

	base := asked
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}

	base = strings.TrimSuffix(base, ext)

	if strings.TrimSpace(base) == "" {
		switch {
		case len(x.Tables) == 1:
			base = x.Tables[0]
		case len(x.Tables) > 1:
			base = x.Schema
		default:
			base = "result"
		}
	}

	return safeName(base) + ext
}

// createMCPDownload stores an export and returns the link that runs it.
func (s *Server) createMCPDownload(ctx context.Context, caller *mcpCaller, g *store.Grant, x mcpExportRequest) (string, time.Time, error) {
	raw, err := json.Marshal(x)
	if err != nil {
		return "", time.Time{}, err
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", time.Time{}, err
	}

	tag, err := s.instanceTag(ctx)
	if err != nil {
		return "", time.Time{}, err
	}

	// The tag tells another dataport instance the link is not its own.
	key := tag + "." + base64.RawURLEncoding.EncodeToString(secret)
	expires := time.Now().Add(mcpExportTTL).UTC().Truncate(time.Second)

	if err := s.store.CreateMCPDownload(ctx, &store.MCPDownload{
		KeyHash: auth.HashSecret(key), UserID: caller.user.ID, TokenID: caller.token.ID, ConnectionID: g.Connection.ID,
		Request: string(raw), ExpiresAt: expires.UnixMilli(),
	}); err != nil {
		return "", time.Time{}, fmt.Errorf("save the download link; %w", err)
	}

	return strings.TrimRight(caller.base, "/") + mcpExportPath + key, expires, nil
}

// mcpDownload serves a download link. It takes no bearer token: the agent's
// curl does not have the MCP client's, and the link is its own one-time
// credential. Everything the tool checked is checked again, as access may
// have changed since.
func (s *Server) mcpDownload(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")

	fail := func(code int, msg string) {
		http.Error(w, msg, code)
	}

	key := r.PathValue("key")
	if key == "" || len(key) > 100 {
		fail(http.StatusNotFound, "unknown download link")

		return
	}

	// Link previews and scanners send HEAD; only a GET may use up the link.
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(http.StatusMethodNotAllowed, "download the file with GET")

		return
	}

	d, err := s.store.TakeMCPDownload(r.Context(), auth.HashSecret(key))
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Error("open mcp download", "error", err)
			fail(http.StatusInternalServerError, "cannot open the download link")

			return
		}

		if t, _, ok := strings.Cut(key, "."); ok {
			if own, err := s.instanceTag(r.Context()); err == nil && t != own {
				fail(http.StatusNotFound, "this dataport instance did not make this download link: open it at the address the export returned")

				return
			}
		}

		fail(http.StatusGone, "this download link was used already or has expired: ask the agent for a new one")

		return
	}

	if !s.mcpCfg().ExportEnabled {
		fail(http.StatusForbidden, "an administrator turned exports for agents off")

		return
	}

	caller, err := s.downloadCaller(r.Context(), d)
	if err != nil {
		fail(http.StatusForbidden, "the access this link was made with is no longer valid")

		return
	}

	var x mcpExportRequest
	if err := json.Unmarshal([]byte(d.Request), &x); err != nil {
		fail(http.StatusInternalServerError, "cannot read the download link")

		return
	}

	g, password, err := s.mcpGrantOf(r.Context(), caller, d.ConnectionID)
	if err != nil {
		fail(http.StatusForbidden, mcpEngineError(err).Error())

		return
	}

	// A connection changed to another kind of database since is refused.
	if kind := engine.KindOf(g.Connection.DBType); kind != cmpOr(x.Kind, engine.KindSQL) {
		fail(http.StatusConflict, "the connection changed since this link was made: ask the agent for a new one")

		return
	}

	run, _ := s.mcpExportRun(caller, g, password, x)
	run.gzip = !strings.HasSuffix(x.Filename, ".zip") && acceptsGzip(r)
	run.fail = func(err error) { fail(http.StatusUnprocessableEntity, mcpEngineError(err).Error()) }

	s.streamExport(w, r, run)
}

// mcpExportRun is what an export runs, for a download link or an upload.
func (s *Server) mcpExportRun(caller *mcpCaller, g *store.Grant, password string, x mcpExportRequest) (exportRun, time.Duration) {
	timeout := s.timeout(g.Connection)
	if t := s.mcpCfg().ExportTimeout; t > 0 {
		timeout = s.capTimeout(t)
	}

	// A cap lowered since the link was made applies too.
	limit := exportLimit(x.MaxRows, s.mcpCfg().ExportMaxRows)

	run := exportRun{
		user: caller.user, grant: g, password: password, name: x.Filename, source: "mcp",
	}

	switch {
	case x.Docs != nil:
		run.what = describeCall("export "+x.Format, x.Docs.Ref.String(), map[string]any{
			"filter": x.Docs.Filter, "projection": x.Docs.Projection, "sort": x.Docs.Sort, "pipeline": x.Docs.Pipeline, "statement": x.Docs.Statement,
		})
		run.write = s.documentExportWriter(g, password, *x.Docs, x.Format, limit, timeout)
	case x.Keys != nil:
		run.what = describeCall("export "+x.Format, "db"+strconv.Itoa(x.Keys.DB), map[string]any{"pattern": x.Keys.Pattern, "type": x.Keys.Type})
		run.write = s.keyExportWriter(g, password, *x.Keys, x.Format, limit, timeout)
	default:
		run.req = engine.ExportRequest{
			Schema: x.Schema, Tables: x.Tables, Format: x.Format, Structure: x.Structure, Data: true,
			Query: x.SQL, Timeout: timeout, MaxRows: limit,
		}

		run.what = fmt.Sprintf("-- export %s\n%s", x.Format, engine.Redact(x.SQL))
		if x.SQL == "" {
			run.what = fmt.Sprintf("-- export %s of %s: %s", x.Format, orAll(x.Schema), strings.Join(x.Tables, ", "))
		}
	}

	return run, timeout
}

// withTimeout bounds an export of a database that runs no SQL, as the
// engine does for SQL ones.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d > 0 {
		return context.WithTimeout(ctx, d)
	}

	return context.WithCancel(ctx)
}

// documentExportWriter writes every document of an export.
func (s *Server) documentExportWriter(g *store.Grant, password string, req datastore.ExportDocuments, format string, limit int64,
	timeout time.Duration,
) func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
	return func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
		stats := &engine.ExportStats{}

		d, err := s.documentStore(g, password)
		if err != nil {
			return nil, err
		}
		defer d.Close()

		exp, ok := d.(datastore.DocumentExporter)
		if !ok {
			return nil, errors.New("this connection cannot be exported")
		}

		ctx, cancel := withTimeout(ctx, timeout)
		defer cancel()

		bw := bufio.NewWriterSize(w, 64<<10)
		rw := newRecordWriter(bw, format, projectedColumns(req.Projection), limit)

		err = exp.ExportDocuments(ctx, req, rw.write)

		return finishRecords(rw, bw, stats, err)
	}
}

// keyExportWriter writes every key of an export as an object with its key,
// type, time to live and value.
func (s *Server) keyExportWriter(g *store.Grant, password string, req datastore.ExportKeys, format string, limit int64,
	timeout time.Duration,
) func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
	return func(ctx context.Context, w io.Writer) (*engine.ExportStats, error) {
		stats := &engine.ExportStats{}

		k, err := s.keyValueStore(g, password)
		if err != nil {
			return nil, err
		}

		exp, ok := k.(datastore.KeyValueExporter)
		if !ok {
			return nil, errors.New("this connection cannot be exported")
		}

		ctx, cancel := withTimeout(ctx, timeout)
		defer cancel()

		bw := bufio.NewWriterSize(w, 64<<10)
		rw := newRecordWriter(bw, format, []string{"key", "type", "ttl", "length", "truncated", "binary", "value"}, limit)

		err = exp.ExportKeys(ctx, req, func(v *datastore.KVValue) error {
			b, err := json.Marshal(v)
			if err != nil {
				return err
			}

			return rw.write(b)
		})

		return finishRecords(rw, bw, stats, err)
	}
}

// finishRecords ends a record export: a limit reached is no error, and the
// file is closed either way when nothing failed.
func finishRecords(rw *recordWriter, bw *bufio.Writer, stats *engine.ExportStats, err error) (*engine.ExportStats, error) {
	if errors.Is(err, errRecordLimit) {
		err = nil
	}

	stats.Rows, stats.Truncated = rw.rows, rw.truncated

	if err != nil {
		_ = bw.Flush()

		return stats, err
	}

	if err := rw.close(); err != nil {
		return stats, err
	}

	return stats, bw.Flush()
}

// projectedColumns are the fields a projection keeps, which become the CSV
// columns; nil when it keeps all or names fields to leave out.
func projectedColumns(projection json.RawMessage) []string {
	if len(projection) == 0 {
		return nil
	}

	names := fieldOrder(projection)

	var m map[string]any
	if json.Unmarshal(projection, &m) != nil {
		return nil
	}

	out := make([]string, 0, len(names))
	hasID := false

	for _, n := range names {
		switch v := m[n].(type) {
		case bool:
			if !v {
				if n == "_id" {
					hasID = true

					continue
				}

				return nil
			}
		case float64:
			if v == 0 {
				if n == "_id" {
					hasID = true

					continue
				}

				return nil
			}
		}

		if n == "_id" {
			hasID = true
		}

		out = append(out, n)
	}

	// MongoDB keeps _id unless the projection leaves it out.
	if !hasID {
		out = append([]string{"_id"}, out...)
	}

	return out
}

// downloadCaller is the caller a download link was made for, if the user
// and the token are still valid.
func (s *Server) downloadCaller(ctx context.Context, d *store.MCPDownload) (*mcpCaller, error) {
	user, err := s.store.GetUser(ctx, d.UserID)
	if err != nil {
		return nil, err
	}

	if user.Disabled {
		return nil, store.ErrNotFound
	}

	token, err := s.store.GetAccessToken(ctx, d.UserID, d.TokenID)
	if err != nil {
		return nil, err
	}

	if token.ExpiresAt > 0 && time.Now().UnixMilli() > token.ExpiresAt {
		return nil, store.ErrNotFound
	}

	return &mcpCaller{user: user, token: token, scope: token.ConnectionID}, nil
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(coding), "gzip") && strings.ReplaceAll(params, " ", "") != "q=0" {
			return true
		}
	}

	return false
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
