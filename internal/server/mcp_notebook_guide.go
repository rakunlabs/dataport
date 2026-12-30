package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/engine"
)

// guideProgram is the program of the guide's example; a test runs it.
const guideProgram = `def run(ctx):
    sent = 0
    for rows in ctx.batches("source", size=500):
        items = [{"id": r["id"], "name": r["name"].strip()} for r in rows]
        res = ctx.run("push", rows=items)
        if not res.ok:
            fail("stopped after %d rows: %s" % (sent, res.error))
        sent += len(items)
    print("sent", sent)
    return [{"sent": sent}]
`

// guideTableProgram and the cells around it in the guide are run by a test.
const guideTableProgram = `def run(ctx):
    written = 0
    for rows in ctx.batches("source", size=1000):
        for r in rows:
            r["name"] = r["name"].strip()
        res = ctx.run("write", rows=rows)
        if not res.ok:
            fail("stopped after %d rows: %s" % (written, res.error))
        written += res.count
        print("written", written)
    return [{"written": written}]
`

// guideMailText is the email template of the guide; a test renders it.
const guideMailText = `<h3>{{ .notebook.name }}: {{ .run.status }}</h3>
{{ if .run.error }}<p>{{ .run.error }}</p>{{ end }}
<table>
{{ range .run.cells }}<tr><td>{{ .path }}</td><td>{{ .status }}</td><td>{{ .rows }} rows</td></tr>
{{ end }}</table>
<p>{{ .time }}{{ if .url }}, <a href="{{ .url }}">open dataport</a>{{ end }}</p>
`

const notebookGuide = `# Writing dataport notebooks

A notebook is a list of cells. Save it with dataport_save_notebook (every cell, each time), try it with preview, then run it with dataport_run_notebook. Saving checks names, templates and program syntax and tells what is wrong.

## Steps
1. dataport_list_connections for names, kinds and access; read the tables involved with dataport_describe_table. Never guess columns.
2. Ask the user what you cannot read: the target, whether to replace all rows or add new ones, and which column tells new rows.
3. Save, preview, show the user what it would write, then run. Check the result, for example by counting the target.
4. Only when the user wants it regularly: publish, schedule, try the schedule once.

## Which recipe
- Copy a table as it is: one transfer cell, no program. wipe replaces all rows in one transaction, so a failure keeps the old ones.
- Change rows in Python on the way: "Rows into a table" below.
- Only new rows: "Only new rows" below.
- Rows that changed: write them into a staging table (transfer with wipe), then a write cell merges it into the target (INSERT ... SELECT ... ON CONFLICT DO UPDATE, MERGE or the database's own form).
- To an API: "A large table to an API" below.
- A report by email: a program that reads ctx.cells and calls ctx.email.

## Which cell for what
- SQL (connection, sql): reads rows. Set template to bind inputs: {{ param .data.x }}.
- transfer: SQL rows into a table of another connection, streamed. Prefer it for database to database. With given true it writes the rows a program hands it.
- request: rows from an HTTP API. Set paging when the API pages its lists, and total when it reports a count.
- sink: rows to an HTTP API as JSON or CSV. from names the cell whose rows it sends. batch is rows per request. ctx.run gives one row per request with status and response, the answer as text for json.decode. It is cut after 64 KiB, so name the fields you need in answer, such as ["payload.nodes"], when the API answers with a long list.
- compare: rows of one cell missing in another. check: stop unless a cell has an allowed number of rows. Put a check before anything that deletes.
- program: Starlark, for reshaping rows, loops, conditions, large tables in batches, and email.
Use plain cells where they are enough; use a program when there is logic.

HTTP cells use connections of kind http. dataport_list_connections lists the requests each allows as METHOD /path, where * is one path segment and a final ** any that follow. Other paths are refused.

## Programs
Starlark looks like Python but has no import, class, while, try, f-strings or generators. Define run(ctx); return a list of dicts, or None.
- ctx.cells["name"]: all rows of a cell listed in dependencies.
- ctx.batches("name", size=1000, data={...}): loop over the rows of a SQL cell in lists of size, read from the database as the loop goes. No row limit applies and only one batch is in memory. Use it for large tables. With group_by="column" rows with the same value are never split over two lists: order the query by that column first; a group larger than size is an error. Set batch of the sink to at least size, or it splits the list again.
- ctx.run("name", data={...}, rows=[...]): run a cell now; returns ok, error, rows, count. rows are for a sink or a transfer with given true, which writes them into its table in one transaction; count is then the rows written and rows the skipped ones. A refused request or insert gives ok False and does not stop the program: always check it.
- ctx.email(to=[...], subject="...", text="...", attachments={"a.csv": csv.encode(rows)}, html="<p>...</p>"): needs email true. html is optional; wrap every value in it with html.escape(value).
- ctx.state: a dict of values kept between runs, saved when the whole run completes or by ctx.save_state(). Show or reset it with dataport_notebook_state. To load only new rows ask the target instead, as below; use state only when the target cannot tell.
- print(...) lines are kept with the run: read them in dataport_notebook_runs with one run id, also while it goes.
- ctx.data (inputs), ctx.user, print(...), fail("message").
- csv.encode(rows, columns=[...]), csv.decode(text), json.encode, json.decode, regex.matches, regex.find_all, regex.replace(pattern, text, with), math, time.
Cells used by ctx.run or ctx.batches go into calls and should be manual, or they also run on their own with the notebook. A sink or transfer fed by the program has given true and manual true. A transfer with wipe empties its table at the first call of a run and adds to it afterwards.
Rows are dicts: r["id"], not r.id. NULL is None. Whole numbers beyond 2^53 and exact decimals arrive as text.

## Example: Rows into a table
cells:
- {"path": "source", "manual": true, "connection": "SOURCE", "sql": "SELECT id, name FROM customers ORDER BY id"}
- {"path": "write", "manual": true, "transfer": {"connection": "TARGET", "table": "customers_copy", "given": true}}
- {"path": "main", "program": {"calls": ["source", "write"], "code": CODE}}
CODE:
` + guideTableProgram + `
The keys of the rows are the columns of the target; map others in mappings. Set schema where the database has schemas. Each call is committed by itself. SQLite and DuckDB cannot be written while ctx.batches reads the same file.

## Example: Only new rows
The same program and write cell; the source asks the target how far it is. "last" runs first by itself, so it is not in calls.
cells:
- {"path": "last", "manual": true, "connection": "TARGET", "sql": "SELECT COALESCE(MAX(id), 0) AS id FROM customers_copy"}
- {"path": "source", "manual": true, "connection": "SOURCE", "template": true, "dependencies": ["last"], "sql": "SELECT id, name FROM customers WHERE id > {{ param (index .cells.last 0).id }} ORDER BY id"}
- {"path": "write", "manual": true, "transfer": {"connection": "TARGET", "table": "customers_copy", "given": true}}
- {"path": "main", "program": {"calls": ["source", "write"], "code": CODE}}
Keep the ORDER BY: when a run stops halfway, the next goes on after the last row written. This finds neither changed nor deleted rows.

## Example: A large table to an API in batches
cells:
- {"path": "source", "manual": true, "connection": "DATABASE", "sql": "SELECT id, name FROM customers ORDER BY id"}
- {"path": "push", "manual": true, "sink": {"connection": "HTTP CONNECTION", "given": true, "path": "/v1/items/import", "batch": 500, "body": "{\"items\": {{ .rows | json }}}"}}
- {"path": "main", "program": {"calls": ["source", "push"], "code": CODE}}
CODE:
` + guideProgram + `
## Running and scheduling
- A foreground run ends when your call does. Use background for long runs and follow them with dataport_notebook_runs. A program that writes to production, or sends email, asks while it runs and so needs a foreground run.
- The query behind ctx.batches stays open for the whole loop: its time limit covers the loop, waiting for the user included. Set timeout_sec on that cell for long loops.
- To run it regularly, publish it with dataport_publish_notebook, then use dataport_save_notebook_schedule. Scheduled runs ask nobody: production databases and APIs need an administrator to allow schedules on the connection, emptying a table (wipe, or DELETE without WHERE) needs allow_every_row on the schedule, and programs may send email. The schedule itself can email on failure or success, with subject and text templates in mail.
- Try a schedule with dataport_run_notebook_schedule and its email with dataport_notebook_schedule_mail. To look after schedules, list them, or list dataport_notebook_runs with source schedule and status failed; one run id tells the errors.
- A time is skipped while the run before still goes. Set alert_after_hours so the user hears when nothing completed for too long. retries runs a failed notebook again from its first cell: only offer it when repeating the writes does no harm, as with a transfer with wipe.
- For a day that moves with the schedule, compute it in the SQL template instead of an input: {{ dateInZone "2006-01-02" (now | dateModify "-24h") "Europe/Istanbul" | param }}.

## The emails of a schedule
Set notify_emails for who is told when a run fails, and mail.success true to tell them about completed runs too. Without own wording a standard text is sent. To word it, set mail: subject and text for a failed run, success_subject and success_text for a completed one, html true when the texts are HTML. mail replaces all of the saved wording, so pass the parts to keep too.
1. Save the schedule with enabled false; that asks nobody.
2. Show the user the email with dataport_notebook_schedule_mail, once as it is and once with success true. mail tries other wording without saving it, send true sends a test the user confirms.
3. Save the wording, then turn the schedule on. Compare next_runs with the times the user asked for.
Subject: {{ .notebook.name }} {{ .run.status }}
Text, with html true, good for both:
` + guideMailText + `
The email has counts and errors but no rows. To send rows, such as a daily report, use a program with ctx.email.

## When it fails
- "is not among the cells this program may run": add the cell to calls.
- "needs a confirmation": the client cannot ask the user, or the run is in the background. Let the user run it in dataport.
- "an administrator has not allowed schedules to write": tell the user; an administrator sets it on the connection. Do not look for another way in.
- a duplicate key while writing: the rows are there already. Use "Only new rows", wipe, or a staging table; skip_error only when skipping them is right.

## Safety
- Requests and emails already sent are not undone when a later step fails. Prefer APIs whose writes can be repeated, and offer a dry_run input when the API has one.
- preview runs reading cells and stops a program before its first write or email, showing it.
- Writes to production, and every email of a program you run, ask the user first; the user may allow the later ones of the same cell at once. Do not ask the user to weaken this.
`

type notebookGuideOut struct {
	Guide string `json:"guide"`
}

func (s *Server) registerNotebookGuide(server *mcp.Server) {
	closed := false

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "notebook_guide",
		Annotations: &mcp.ToolAnnotations{Title: "How to write notebooks", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
		Description: "How to write notebooks: the steps, which recipe and cell type to use, the Starlark program API, examples to copy (rows into a table, only new rows, a table to an API), schedules, common errors and what this server allows. " +
			"Read it before writing a notebook that moves data, uses HTTP cells or programs, or runs on a schedule.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, notebookGuideOut, error) {
		caller, err := callerOf(req)
		if err != nil {
			return nil, notebookGuideOut{}, err
		}

		if !s.notebooksAllowed(ctx, caller.user) {
			return nil, notebookGuideOut{}, errNotebooksOff
		}

		var b strings.Builder

		b.WriteString(notebookGuide + "\n## This server\n")

		if s.notebookCfg().Programs {
			b.WriteString("- Programs are allowed.\n")
		} else {
			b.WriteString("- Programs are turned off; an administrator can allow them under Server limits. Use the other cells.\n")
		}

		cfg, err := s.notificationConfig(ctx)

		switch {
		case err != nil:
			return nil, notebookGuideOut{}, err
		case cfg.Mail == "" || len(cfg.ProgramTo) == 0:
			b.WriteString("- Programs cannot send email here; an administrator has to set it up.\n")
		default:
			b.WriteString("- Programs may email: " + strings.Join(cfg.ProgramTo, ", ") + "\n")
		}

		allowed := slices.Concat(cfg.ProgramTo, cfg.To)
		slices.Sort(allowed)
		allowed = slices.Compact(allowed)

		switch {
		case cfg.Mail == "":
			b.WriteString("- Schedules cannot send email here; an administrator has to set it up.\n")
		case caller.user.IsAdmin():
			b.WriteString("- Schedules may email anyone, also with own wording.\n")
		case len(allowed) == 0:
			b.WriteString("- Schedules may email anyone the standard text; own wording needs recipients an administrator allows.\n")
		default:
			b.WriteString("- Schedules may email anyone the standard text, and own wording to: " + strings.Join(allowed, ", ") + "\n")
		}

		if d := s.notebookCfg().MaxDuration; d > 0 {
			fmt.Fprintf(&b, "- A run ends after %s.\n", d)
		}

		fmt.Fprintf(&b, "- A cell run whole returns at most %d rows.\n", s.rowCeiling())

		return nil, notebookGuideOut{Guide: b.String()}, nil
	})
}

// allowedRequests lists what an HTTP connection lets cells call; empty for
// other kinds.
func allowedRequests(dbType string, options map[string]string) []string {
	if engine.KindOf(dbType) != engine.KindHTTP {
		return nil
	}

	var out []string

	for line := range strings.Lines(options["allow"]) {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}

	return out
}
