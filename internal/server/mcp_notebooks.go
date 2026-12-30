package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/store"
)

// Notebook tools let an agent manage the notebooks of its user: read, write
// and run them, follow background runs, publish and share. They act exactly
// as the user does in the workspace: notebook permissions, database grants,
// the token's scope and read-only flag, and production confirmation apply.

// ////////////////////////////////////////////
// tool types

type mcpNotebookRef struct {
	Notebook string `json:"notebook" jsonschema:"notebook id or path, from dataport_list_notebooks"`
}

type mcpNotebookSummary struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Path             string `json:"path"`
	Permission       string `json:"permission" jsonschema:"your permission: view, run, edit or owner"`
	Version          int    `json:"version" jsonschema:"saved draft version; pass it back when saving or running"`
	PublishedVersion int    `json:"published_version,omitempty" jsonschema:"version served by the endpoint; absent when unpublished"`
	Endpoint         string `json:"endpoint,omitempty" jsonschema:"path of the published HTTP endpoint"`
	UpdatedAt        int64  `json:"updated_at"`
}

type mcpMapping struct {
	Source     string `json:"source" jsonschema:"column of the source query"`
	Target     string `json:"target" jsonschema:"column of the target table"`
	SourceType string `json:"source_type,omitempty" jsonschema:"read the source value as string, number or date first, before the template; omit to keep it"`
	Type       string `json:"type,omitempty" jsonschema:"convert to string, number or date; omit to keep the value"`
	Nullable   bool   `json:"nullable,omitempty" jsonschema:"allow NULL"`
	Template   string `json:"template,omitempty" jsonschema:"value template with mugo functions, the value at '.', for example {{ . | trim | upper }}"`
	Encoding   string `json:"encoding,omitempty" jsonschema:"ISO-8859-1 to decode bytes; omit for UTF-8"`
}

type mcpTransfer struct {
	Connection   string       `json:"connection" jsonschema:"target connection name; writable; on production the user confirms; may be the source connection, except SQLite and DuckDB"`
	Schema       string       `json:"schema,omitempty"`
	Table        string       `json:"table" jsonschema:"existing target table"`
	Wipe         bool         `json:"wipe,omitempty" jsonschema:"DELETE the target rows first, in the same transaction"`
	Batch        int          `json:"batch,omitempty" jsonschema:"rows per insert, 1-500; default 100"`
	SkipError    string       `json:"skip_error,omitempty" jsonschema:"skip rows whose insert error contains this text (PostgreSQL, MySQL, MariaDB, SQLite)"`
	SkipErrors   []string     `json:"skip_errors,omitempty" jsonschema:"more error texts that skip a row"`
	SkipAll      bool         `json:"skip_all,omitempty" jsonschema:"skip a row on any insert error; errors of the session such as a missing table still stop"`
	MaxSkipped   int          `json:"max_skipped,omitempty" jsonschema:"stop and roll back once more rows were skipped; 0 for no limit"`
	Given        bool         `json:"given,omitempty" jsonschema:"the rows come from the program that calls the cell; leave out connection and sql of the cell, and set manual. wipe then empties the table at the first call of a run only"`
	KeepUnmapped bool         `json:"keep_unmapped,omitempty" jsonschema:"also copy source columns without a mapping, under their own name"`
	Mappings     []mcpMapping `json:"mappings,omitempty" jsonschema:"omit to copy every source column under its own name"`
}

type mcpSink struct {
	Connection      string            `json:"connection" jsonschema:"connection of db_type http; its administrator fixes the address, account and allowed paths"`
	From            string            `json:"from,omitempty" jsonschema:"send the rows of this read-only cell; leave out connection and sql of the cell then"`
	Method          string            `json:"method,omitempty" jsonschema:"POST (default), PUT, PATCH or DELETE"`
	Path            string            `json:"path" jsonschema:"path template below the connection's address, for example /v1/items/{{ .data.namespace }}/import; values are URL-escaped"`
	Headers         map[string]string `json:"headers,omitempty" jsonschema:"extra header templates; .user is the username the run uses"`
	Body            string            `json:"body,omitempty" jsonschema:"JSON body template; values print as JSON, so never put quotes around them, as in {{ .data.dry_run }} or {{ .rows | json }}. Empty sends no body"`
	Batch           int               `json:"batch,omitempty" jsonschema:"most rows per request, 1-10000; default 1000. With 1 the row is .row in path, headers and body"`
	GroupBy         string            `json:"group_by,omitempty" jsonschema:"column whose equal values stay in one request"`
	NullValues      []string          `json:"null_values,omitempty" jsonschema:"texts sent as JSON null, for example an empty string"`
	ContinueOnError bool              `json:"continue_on_error,omitempty" jsonschema:"send the remaining requests after a refused one; by default the first error stops"`
	Given           bool              `json:"given,omitempty" jsonschema:"the rows come from the program that calls the cell; leave out from, and connection and sql of the cell, and set manual"`
	Format          string            `json:"format,omitempty" jsonschema:"csv sends the rows as a CSV file instead of the JSON body; batch may then be up to 1000000"`
	Columns         []string          `json:"columns,omitempty" jsonschema:"columns of the CSV file, in order; omit for all by name"`
	Answer          []string          `json:"answer,omitempty" jsonschema:"dotted paths kept of a JSON answer, for example payload.nodes; the rows of ctx.run then hold only these in response, nested as in the answer. Set it when the API answers with a long list: without it an answer is cut after 64 KiB and may not decode"`
}

type mcpProgram struct {
	Code  string   `json:"code" jsonschema:"Starlark (Python-like; no import, while, try or classes) defining run(ctx), which returns a list of dicts or None. ctx.cells[path] are the rows of a dependency, ctx.data the inputs, ctx.user the username. ctx.run(cell, data={...}, rows=[...]) runs a cell of calls anew, with the cells it needs, and returns ok, error, rows and count; rows is for sinks and transfers. ctx.state is a dict remembered between runs, saved when the run completes or by ctx.save_state(). ctx.batches(cell, size=1000, data={...}, group_by=column) loops over a SQL cell of calls in lists of rows, without holding them all or a row limit; the optional group_by keeps equal values of a column in one list and needs the query ordered by it. ctx.email(to=[...], subject=..., text=..., attachments={name: text}, html=...) sends an email; put values into html with html.escape(value). json, csv (encode, decode), regex (matches, find_all, replace), math and time are available; fail(message) stops the run"`
	Calls []string `json:"calls,omitempty" jsonschema:"cells ctx.run and ctx.batches may run; usually manual ones. Leave out cells those depend on"`
	Email bool     `json:"email,omitempty" jsonschema:"allow ctx.email, to recipients an administrator allows"`
}

type mcpRequest struct {
	Path    string            `json:"path" jsonschema:"path template to GET below the connection's address"`
	Headers map[string]string `json:"headers,omitempty"`
	Rows    string            `json:"rows,omitempty" jsonschema:"dotted path of the list in the JSON answer, for example data.items; omit when the answer is the list"`
	Paging  *mcpPaging        `json:"paging,omitempty" jsonschema:"read every page of the list; without it only one request is made, so set it for any API that pages"`
	Total   string            `json:"total,omitempty" jsonschema:"dotted path of the API's own row count; the cell fails when another number of rows was read. Set it whenever the API reports one"`
	Format  string            `json:"format,omitempty" jsonschema:"csv reads a CSV file with a header line; without paging, rows and total"`
}

type mcpPaging struct {
	Type  string `json:"type" jsonschema:"next: the answer holds the next page's address at path; link: the Link header does; cursor: the answer holds a cursor at path, sent back as param; page: param counts up from start until a page is empty; offset: param is the rows read so far"`
	Path  string `json:"path,omitempty" jsonschema:"dotted path in the answer, for next and cursor"`
	Param string `json:"param,omitempty" jsonschema:"query parameter, for cursor, page and offset. Put a page size into the request path"`
	Start *int   `json:"start,omitempty" jsonschema:"first page number (default 1) or offset (default 0)"`
}

type mcpCheck struct {
	From    string `json:"from" jsonschema:"cell whose rows are counted"`
	Min     *int   `json:"min,omitempty" jsonschema:"fewest rows allowed"`
	Max     *int   `json:"max,omitempty" jsonschema:"most rows allowed"`
	Message string `json:"message,omitempty" jsonschema:"added to the error"`
}

type mcpCompare struct {
	Left       string   `json:"left" jsonschema:"cell whose rows are returned"`
	Right      string   `json:"right" jsonschema:"cell the rows are looked up in"`
	Keys       []string `json:"keys" jsonschema:"columns that identify a row, named the same in both cells"`
	AllowEmpty bool     `json:"allow_empty,omitempty" jsonschema:"accept a right cell without rows, which returns every row of left; refused by default"`
}

type mcpCell struct {
	ID           string       `json:"id,omitempty" jsonschema:"keep a cell's id when updating it; omit for a new cell"`
	Path         string       `json:"path" jsonschema:"unique cell name: a letter, then letters, digits, _ or -; other cells read its rows as .cells.<path>"`
	Description  string       `json:"description,omitempty"`
	Connection   string       `json:"connection,omitempty" jsonschema:"connection name from dataport_list_connections; may be omitted on an endpoint for one connection"`
	SQL          string       `json:"sql,omitempty" jsonschema:"required except for request, compare, check, program and a sink with from or given"`
	Enabled      *bool        `json:"enabled,omitempty" jsonschema:"default true; disabled cells are skipped"`
	Output       *bool        `json:"output,omitempty" jsonschema:"return the rows; default true"`
	Collapsed    bool         `json:"collapsed,omitempty"`
	Template     bool         `json:"template,omitempty" jsonschema:"render the SQL as a template: bind values with {{ param .data.x }} and read dependencies as .cells.<path>"`
	Write        bool         `json:"write,omitempty" jsonschema:"the cell changes data; cells read only by default"`
	MaxRows      int          `json:"max_rows,omitempty" jsonschema:"rows per statement: 0 the connection default, -1 the notebook maximum"`
	TimeoutSec   *int         `json:"timeout_sec,omitempty"`
	Dependencies []string     `json:"dependencies,omitempty" jsonschema:"paths of read-only cells to run first"`
	Transfer     *mcpTransfer `json:"transfer,omitempty" jsonschema:"stream this cell's query result, or with given the rows of a program, into a table; needs write"`
	Sink         *mcpSink     `json:"sink,omitempty" jsonschema:"send this cell's query result to an HTTP API as JSON; needs write"`
	Request      *mcpRequest  `json:"request,omitempty" jsonschema:"read rows from the cell's connection, an HTTP API, instead of running SQL"`
	Compare      *mcpCompare  `json:"compare,omitempty" jsonschema:"return the rows of one cell that another lacks, instead of running SQL"`
	Check        *mcpCheck    `json:"check,omitempty" jsonschema:"stop the run unless a cell has an allowed number of rows, and pass those rows on; let a sink that deletes or terminates take its rows from a check"`
	Program      *mcpProgram  `json:"program,omitempty" jsonschema:"transform rows, or run other cells and send email by condition, in Starlark; an administrator must have turned programs on. Its write flag follows from what it may do"`
	Manual       bool         `json:"manual,omitempty" jsonschema:"leave the cell out when the whole notebook runs; it runs alone, for a cell that needs it, or when a program calls it. Set it on cells a program calls"`
}

type mcpParameter struct {
	Name     string `json:"name"`
	Type     string `json:"type" jsonschema:"string, number, boolean or json"`
	Required bool   `json:"required,omitempty"`
	Default  any    `json:"default,omitempty"`
}

type mcpShare struct {
	Everyone   bool   `json:"everyone,omitempty" jsonschema:"share with every user who may use notebooks; give no user or group then"`
	User       string `json:"user,omitempty" jsonschema:"username; give user, group or everyone"`
	Group      string `json:"group,omitempty" jsonschema:"group name"`
	Permission string `json:"permission" jsonschema:"view, run (view and run) or edit (view, run and save)"`
}

type mcpNotebook struct {
	mcpNotebookSummary
	Cells      []mcpCell      `json:"cells"`
	Parameters []mcpParameter `json:"parameters"`
	SharedWith []mcpShare     `json:"shared_with,omitempty" jsonschema:"only shown to the owner"`
}

type listNotebooksOut struct {
	Notebooks []mcpNotebookSummary `json:"notebooks"`
}

type saveNotebookIn struct {
	Notebook   string         `json:"notebook,omitempty" jsonschema:"id or path of the notebook to update; omit to create one"`
	Name       string         `json:"name"`
	Path       string         `json:"path" jsonschema:"notebook path, also the endpoint path: a letter, then letters, digits, _ or -"`
	Version    int            `json:"version,omitempty" jsonschema:"version from dataport_get_notebook; required when updating, so you never overwrite someone else's change"`
	Cells      []mcpCell      `json:"cells" jsonschema:"every cell, in order; this replaces the whole document"`
	Parameters []mcpParameter `json:"parameters,omitempty"`
	Private    bool           `json:"private,omitempty" jsonschema:"new notebooks only: share it with nobody instead of everyone; refused where the administrator does not allow private notebooks"`
}

type runNotebookIn struct {
	pageIn

	Notebook   string         `json:"notebook" jsonschema:"notebook id or path"`
	Cell       string         `json:"cell,omitempty" jsonschema:"run only this cell and its dependencies; omit for every enabled cell"`
	Inputs     map[string]any `json:"inputs,omitempty" jsonschema:"values of the notebook parameters"`
	Version    int            `json:"version,omitempty" jsonschema:"refuse to run if the saved draft is no longer this version"`
	Published  bool           `json:"published,omitempty" jsonschema:"run the published snapshot instead of the saved draft"`
	Preview    bool           `json:"preview,omitempty" jsonschema:"run the read-only cells and show the rendered SQL of write cells without running them"`
	Background bool           `json:"background,omitempty" jsonschema:"return a run id at once; follow it with dataport_notebook_runs. Background results are not kept"`
	MaxRows    int            `json:"max_rows,omitempty" jsonschema:"rows to return per statement; at most the server's row_limit, which the result reports"`
}

type mcpCellRun struct {
	Path       string       `json:"path"`
	Status     string       `json:"status"`
	Error      string       `json:"error,omitempty"`
	DurationMS int64        `json:"duration_ms"`
	Connection string       `json:"connection,omitempty" jsonschema:"where the cell ran, or sent to"`
	Rows       int64        `json:"rows,omitempty" jsonschema:"how many rows it read, changed or sent"`
	Committed  bool         `json:"committed,omitempty" jsonschema:"the cell's changes were saved"`
	Results    []mcpResult  `json:"results,omitempty"`
	SQL        string       `json:"sql,omitempty" jsonschema:"rendered SQL, or HTTP requests, of a write cell in a preview"`
	Args       []any        `json:"args,omitempty" jsonschema:"values bound to the rendered SQL"`
	HTTP       *httpSummary `json:"http,omitempty" jsonschema:"requests of an HTTP cell with their status"`
	CalledBy   string       `json:"called_by,omitempty" jsonschema:"the program that ran the cell; its rows went to the program and are not shown"`
	Batches    int          `json:"batches,omitempty" jsonschema:"parts a program read the cell in"`
	Omitted    int          `json:"omitted,omitempty" jsonschema:"earlier cells this program ran that are not listed"`
}

type runNotebookOut struct {
	Instance   string       `json:"instance,omitempty" jsonschema:"the dataport instance that ran it"`
	RunID      string       `json:"run_id"`
	Notebook   string       `json:"notebook"`
	Status     string       `json:"status" jsonschema:"completed, failed, cancelled, preview or running (background)"`
	Error      string       `json:"error,omitempty"`
	DurationMS int64        `json:"duration_ms"`
	Cells      []mcpCellRun `json:"cells"`
	RowLimit   int          `json:"row_limit,omitempty"`
}

type notebookRunsIn struct {
	Notebook string `json:"notebook,omitempty" jsonschema:"notebook id or path; omit for the runs of every notebook"`
	Run      string `json:"run,omitempty" jsonschema:"one run id, which also tells the errors of its cells and what programs printed; omit for the latest runs"`
	Status   string `json:"status,omitempty" jsonschema:"only runs that are running, completed, failed or cancelled"`
	Source   string `json:"source,omitempty" jsonschema:"only runs from notebook, schedule, mcp or endpoint"`
	Limit    int    `json:"limit,omitempty" jsonschema:"runs to list, at most 50; default 10"`
}

type mcpRunInfo struct {
	ID         string       `json:"id"`
	Notebook   string       `json:"notebook,omitempty"`
	User       string       `json:"user,omitempty"`
	Status     string       `json:"status"`
	Version    int          `json:"version"`
	Source     string       `json:"source"`
	Error      string       `json:"error,omitempty"`
	DurationMS int64        `json:"duration_ms,omitempty"`
	Cells      []mcpCellRun `json:"cells,omitempty"`
	Errors     []runError   `json:"errors,omitempty" jsonschema:"what the databases and APIs answered, for one run"`
	Output     []runPrint   `json:"output,omitempty" jsonschema:"what programs printed, for one run, also while it goes"`
	CreatedAt  int64        `json:"created_at"`
	UpdatedAt  int64        `json:"updated_at"`
}

type notebookRunsOut struct {
	Runs []mcpRunInfo `json:"runs"`
}

type notebookStateIn struct {
	Notebook string         `json:"notebook"`
	Values   map[string]any `json:"values,omitempty" jsonschema:"every value to remember from now on, replacing all of them; {} forgets everything; omit to only read"`
}

type notebookStateOut struct {
	Values    map[string]any `json:"values"`
	UpdatedAt int64          `json:"updated_at,omitempty"`
}

type cancelRunIn struct {
	Notebook string `json:"notebook"`
	Run      string `json:"run" jsonschema:"run id"`
}

type publishNotebookIn struct {
	Notebook string `json:"notebook"`
	Version  int    `json:"version" jsonschema:"saved version to publish, from dataport_get_notebook"`
	Publish  *bool  `json:"publish,omitempty" jsonschema:"false takes the endpoint down; default true"`
}

type shareNotebookIn struct {
	Notebook string     `json:"notebook"`
	Shares   []mcpShare `json:"shares" jsonschema:"who may use the notebook besides its owner; this replaces the list, an empty list unshares"`
}

type shareNotebookOut struct {
	Shares []mcpShare `json:"shares"`
}

type deleteNotebookOut struct {
	Deleted string `json:"deleted"`
}

type cancelRunOut struct {
	Cancelled string `json:"cancelled"`
}

// ////////////////////////////////////////////
// tools

func (s *Server) registerNotebookReadTools(server *mcp.Server) {
	closed, open := false, true

	s.registerNotebookGuide(server)
	s.registerScheduleReadTools(server)

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "list_notebooks",
		Annotations: &mcp.ToolAnnotations{Title: "List notebooks", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
		Description: "List the notebooks you own or that are shared with you: SQL cells across connections that run in order, " +
			"pass rows to each other and can be published as an HTTP endpoint. Shows your permission and versions.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, listNotebooksOut, error) {
		caller, err := callerOf(req)
		if err != nil {
			return nil, listNotebooksOut{}, err
		}

		if !s.notebooksAllowed(ctx, caller.user) {
			return nil, listNotebooksOut{}, errNotebooksOff
		}

		list, err := s.store.ListNotebooks(ctx, caller.user)
		if err != nil {
			return nil, listNotebooksOut{}, err
		}

		out := listNotebooksOut{Notebooks: []mcpNotebookSummary{}}

		for _, n := range list {
			if caller.scope != "" {
				// The listing carries no document; a scoped caller only
				// sees notebooks that stay within its connection.
				full, err := s.store.GetNotebook(ctx, caller.user, n.ID, false)
				if err != nil || !notebookInScope(full, caller.scope) {
					continue
				}
			}

			out.Notebooks = append(out.Notebooks, s.notebookSummary(n))
		}

		return nil, out, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "get_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Read a notebook", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
		Description: "Return a notebook's saved draft: its cells (connection, SQL, flags, dependencies, transfer settings), " +
			"parameters and version. Read it before changing or running a notebook.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpNotebookRef) (*mcp.CallToolResult, mcpNotebook, error) {
		caller, n, err := s.mcpNotebook(ctx, req, in.Notebook, "view")
		if err != nil {
			return nil, mcpNotebook{}, err
		}

		out, err := s.toMCPNotebook(ctx, caller, n)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "run_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Run a notebook", OpenWorldHint: &open},
		Description: "Run a saved notebook, or one cell with its dependencies, with values for its parameters. Each cell is its own " +
			"transaction: when a later cell fails, earlier changes stay. Write cells need a writable grant and token; on production " +
			"connections the user is asked to confirm the exact SQL and values first. Use preview to see what write cells would run. " +
			"Writes of a program are confirmed while it runs, so those need a foreground run.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in runNotebookIn) (*mcp.CallToolResult, runNotebookOut, error) {
		return s.mcpRunNotebook(ctx, req, in)
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "notebook_runs",
		Annotations: &mcp.ToolAnnotations{Title: "Notebook runs", ReadOnlyHint: true, OpenWorldHint: &closed},
		Description: "Show your recent runs, of one notebook or all, or one run with why it failed, with the status, timing and number of rows of each cell. " +
			"Use it to follow background runs and to look after scheduled ones (source schedule, status failed). Runs keep no rows or input values.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in notebookRunsIn) (*mcp.CallToolResult, notebookRunsOut, error) {
		out, err := s.mcpNotebookRuns(ctx, req, in)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "cancel_notebook_run",
		Annotations: &mcp.ToolAnnotations{Title: "Stop a notebook run", IdempotentHint: true, OpenWorldHint: &closed},
		Description: "Stop one of your running notebook runs. Cells that already finished keep their changes.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in cancelRunIn) (*mcp.CallToolResult, cancelRunOut, error) {
		caller, n, err := s.mcpNotebook(ctx, req, in.Notebook, "run")
		if err != nil {
			return nil, cancelRunOut{}, err
		}

		run, err := s.mcpOwnRun(ctx, caller, n, in.Run)
		if err != nil {
			return nil, cancelRunOut{}, err
		}

		if run.Status != "running" {
			return nil, cancelRunOut{}, fmt.Errorf("run %s is already %s", run.ID, run.Status)
		}

		if err := s.store.CancelNotebookRun(ctx, run.ID); err != nil {
			return nil, cancelRunOut{}, err
		}

		return nil, cancelRunOut{Cancelled: run.ID}, nil
	})
}

func (s *Server) registerNotebookWriteTools(server *mcp.Server) {
	closed := false
	destructive := true
	notDestructive := false

	s.registerScheduleWriteTools(server)

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "save_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Create or update a notebook", DestructiveHint: &notDestructive, OpenWorldHint: &closed},
		Description: "Create a notebook, or replace the saved draft of one you may edit. Send every cell in order. A new notebook is shared with everyone who may use notebooks, to edit; " +
			"set private when the user wants to keep it to themselves. Updates need the " +
			"version from dataport_get_notebook and fail if someone saved since. Saving never changes a published endpoint until it is published again. " +
			"In template cells bind every value with {{ param ... }}, never quoted or printed into the SQL; mugo functions shape values first, " +
			"as in {{ .data.name | trim | upper | param }}. A cell may also read from (request) or send its rows to (sink) an HTTP API " +
			"connection, compare two cells, or check a cell's number of rows, or be a program. Read " + mcpToolPrefix + "notebook_guide first for those.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in saveNotebookIn) (*mcp.CallToolResult, mcpNotebook, error) {
		caller, err := callerOf(req)
		if err != nil {
			return nil, mcpNotebook{}, err
		}

		if caller.token != nil && caller.token.ReadOnly {
			return nil, mcpNotebook{}, errMCPReadOnlyToken
		}

		if !s.notebooksAllowed(ctx, caller.user) {
			return nil, mcpNotebook{}, errNotebooksOff
		}

		var existing *store.Notebook

		if in.Notebook != "" {
			if _, existing, err = s.mcpNotebook(ctx, req, in.Notebook, "edit"); err != nil {
				return nil, mcpNotebook{}, err
			}

			if in.Version == 0 {
				return nil, mcpNotebook{}, errors.New("version is required when updating; call dataport_get_notebook")
			}
		}

		if in.Private {
			if existing != nil {
				return nil, mcpNotebook{}, errors.New("private is for new notebooks; change who may open this one with " + mcpToolPrefix + "share_notebook")
			}

			// Without the setting everyone could open it all the same.
			if s.notebooksShared(ctx) {
				return nil, mcpNotebook{}, errors.New("this dataport does not allow private notebooks: everyone who may use notebooks can open every notebook. " +
					"Nothing was saved; ask the user whether to create it shared")
			}
		}

		doc, err := s.fromMCPDocument(ctx, caller, existing, in.Cells, in.Parameters)
		if err != nil {
			return nil, mcpNotebook{}, err
		}

		if existing != nil {
			if err := s.confirmScheduledChange(ctx, req, caller.user, existing, doc, false); err != nil {
				return nil, mcpNotebook{}, err
			}
		}

		n, err := s.storeNotebook(ctx, caller.user, existing, saveNotebookRequest{Name: in.Name, Path: in.Path, Document: doc, Version: in.Version, Private: in.Private})
		if err != nil {
			return nil, mcpNotebook{}, mcpNotebookError(err)
		}

		out, err := s.toMCPNotebook(ctx, caller, n)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "notebook_state",
		Annotations: &mcp.ToolAnnotations{Title: "What a notebook remembers", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Show what the programs of a notebook you may edit remember between runs (ctx.state), or replace it, for example to load from an earlier point again. " +
			"Only replace it when the user asked for it; the user confirms.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in notebookStateIn) (*mcp.CallToolResult, notebookStateOut, error) {
		out, err := s.mcpNotebookState(ctx, req, in)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "publish_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Publish a notebook", IdempotentHint: true, OpenWorldHint: &closed},
		Description: "Serve a saved version of a notebook you own at its HTTP endpoint, or take the endpoint down. Callers of the " +
			"endpoint use their own access token and database grants. Only publish when the user asked for it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in publishNotebookIn) (*mcp.CallToolResult, mcpNotebookSummary, error) {
		caller, n, err := s.mcpNotebook(ctx, req, in.Notebook, "owner")
		if err != nil {
			return nil, mcpNotebookSummary{}, err
		}

		publish := in.Publish == nil || *in.Publish
		if publish && in.Version == n.Version {
			if err := s.confirmScheduledChange(ctx, req, caller.user, n, n.Document, true); err != nil {
				return nil, mcpNotebookSummary{}, err
			}
		}

		n, err = s.setPublished(ctx, caller.user, n, in.Version, publish)
		if err != nil {
			return nil, mcpNotebookSummary{}, mcpNotebookError(err)
		}

		return nil, s.notebookSummary(n), nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "share_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Share a notebook", IdempotentHint: true, OpenWorldHint: &closed},
		Description: "Set who may view, run or edit a notebook you own, by username, group name or everyone. This replaces the whole list; new notebooks start shared with everyone to edit, unless created private. " +
			"It only limits access where an administrator allows private notebooks; otherwise everyone who may use notebooks can open every notebook. " +
			"Sharing never grants database access: people need their own grants to run it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in shareNotebookIn) (*mcp.CallToolResult, shareNotebookOut, error) {
		_, n, err := s.mcpNotebook(ctx, req, in.Notebook, "owner")
		if err != nil {
			return nil, shareNotebookOut{}, err
		}

		access, err := s.resolveShares(ctx, in.Shares)
		if err != nil {
			return nil, shareNotebookOut{}, err
		}

		if err := s.setNotebookAccess(ctx, n, access); err != nil {
			return nil, shareNotebookOut{}, mcpNotebookError(err)
		}

		shares, err := s.notebookShares(ctx, n)

		return nil, shareNotebookOut{Shares: shares}, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "delete_notebook",
		Annotations: &mcp.ToolAnnotations{Title: "Delete a notebook", DestructiveHint: &destructive, OpenWorldHint: &closed},
		Description: "Delete a notebook you own with its endpoint and run history. It cannot be undone; only delete when the user asked for it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in mcpNotebookRef) (*mcp.CallToolResult, deleteNotebookOut, error) {
		_, n, err := s.mcpNotebook(ctx, req, in.Notebook, "owner")
		if err != nil {
			return nil, deleteNotebookOut{}, err
		}

		if err := s.store.DeleteNotebook(ctx, n.ID); err != nil {
			return nil, deleteNotebookOut{}, err
		}

		return nil, deleteNotebookOut{Deleted: n.Path}, nil
	})
}
