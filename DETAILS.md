# dataport — details

Everything about running and using dataport. The [README](README.md) has the
short version.

- [Run](#run) · [Docker](#docker) · [Configuration](#configuration)
- [Replicas and cluster](#replicas-and-cluster)
- [How access works](#how-access-works) · [Workspace](#workspace)
- [Notebooks and SQL endpoints](#notebooks-and-sql-endpoints)
- [Single sign-on](#single-sign-on) · [Supported databases](#supported-databases) · [MCP](#mcp)

## Run

```sh
make build
DATAPORT_AUTH_ADMIN_PASSWORD=change-me ./bin/dataport
```

Open http://localhost:8080 and sign in as `admin`. Without
`DATAPORT_AUTH_ADMIN_PASSWORD` a password is generated and logged once.

Development: `make run` for the API on :8080 and `make run-ui` for the UI on
:3000. `make env` starts sample PostgreSQL and MySQL databases.

## Docker

```sh
docker run -d -p 8080:8080 -v dataport:/data -v ./databases:/files \
  -e DATAPORT_AUTH_ADMIN_PASSWORD=change-me \
  ghcr.io/rakunlabs/dataport:latest
```

`/data` holds the SQLite store; keep it on a volume and back it up. Set
`DATAPORT_AUTH_SECRET_KEY` too, and back it up with the store. Behind a reverse proxy that rewrites `Host`, pass the
original host in `X-Forwarded-Host` and set `DATAPORT_AUTH_SECURE_COOKIE=true`
when TLS ends at the proxy.

Releases are built by GoReleaser from `v*` tags (`.github/workflows/tag.yml`);
`make snapshot` builds every archive and image locally without publishing.

## Configuration

The app database (users, connections, grants, query log) is SQLite by
default. For several replicas or managed backups use PostgreSQL:

```sh
DATAPORT_STORE_TYPE=postgres \
DATAPORT_STORE_DSN='postgres://dataport:secret@db:5432/dataport?sslmode=require' \
DATAPORT_AUTH_SECRET_KEY='…' \
dataport
```

Tables are created on start; migrations take a lock, so replicas can start
together. When the account that may create tables differs from the one the
application runs with, set `DATAPORT_STORE_MIGRATE_DSN`: migrations then run
on that connection and the application only needs to read and write the
tables. With PostgreSQL set the same `DATAPORT_AUTH_SECRET_KEY` on every
replica. There is no tool to
move an existing SQLite store to PostgreSQL yet.

Configuration is read with [chu](https://github.com/rakunlabs/chu): the
defaults below, then a file, then environment variables, each overriding the
one before. The file is `dataport.yaml` (`.toml`, `.yml` and `.json` work
too) in the current folder or `/etc`, or the path in `CONFIG_FILE`; the
[README](README.md#configuration) has a full example. Environment variables
use the `DATAPORT_` prefix and the key path joined with `_`, so `auth.secret_key`
is `DATAPORT_AUTH_SECRET_KEY`. `.env` and `.env.local` in the current folder
are read too. Secret backends (Vault, Consul, AWS Secrets Manager and SSM,
GCP Secret Manager and Parameter Manager, Azure Key Vault) are built in and
turn on with their own environment variables; `CONFIG_SET_<NAME>=false`
turns one off.

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATAPORT_DATA_DIR` | `./data` | SQLite file |
| `DATAPORT_STORE_TYPE` | `sqlite` | `sqlite` or `postgres` for the app database |
| `DATAPORT_STORE_DSN` | | PostgreSQL connection string, e.g. `postgres://dataport:secret@db:5432/dataport`; for SQLite the database file (default `<data dir>/dataport.db`) |
| `DATAPORT_STORE_MIGRATE_DSN` | | PostgreSQL only: separate connection that creates and migrates the tables; empty uses the store DSN |
| `DATAPORT_STORE_TABLE_PREFIX` | `dataport_` | Prefix of the app tables, to share a database or schema. Before this version it was `dp_`: set it to `dp_` to keep an existing store |
| `DATAPORT_AUTH_SECRET_KEY` | | Encrypts stored connection passwords. Any text; an AES key is derived from it with argon2id. Empty is used as an empty key (a warning is logged), so set one before saving passwords; changing it by hand makes saved ones unreadable: rotate it under Settings → Secret key, which encrypts every saved secret again, then set the new key here before the next restart. Back it up |
| `DATAPORT_AUTH_PREVIOUS_SECRET_KEY` | | The key before a rotation. Secrets it sealed are still read, so replicas keep working while the new key is rolled out; the next rotation seals them with the current key |
| `DATAPORT_AUTH_ADMIN_USERNAME` | `admin` | First admin, created when there are no users |
| `DATAPORT_AUTH_ADMIN_PASSWORD` | generated | |
| `DATAPORT_AUTH_SECURE_COOKIE` | `false` | Force the Secure cookie flag |
| `DATAPORT_AUTH_EXTERNAL_URL` | | Public origin for SSO redirect URIs, e.g. `https://dataport.example.com` |
| `DATAPORT_AUTH_DISABLE_PASSWORD_LOGIN` | `false` | Hide the password form and allow only SSO |
| `DATAPORT_QUERY_FILE_DIR` | | Directory SQLite and DuckDB files are opened from; empty disables file databases |
| `DATAPORT_SERVER_PORT` | `8080` | |
| `DATAPORT_SERVER_BASE_PATH` | | Serve under a sub path such as `/dataport`. The UI uses relative paths, so it works under any base path without a rebuild |

Query, pool, notebook, connection and MCP settings are not configured:
admins set them under *Settings → Server limits*, and these defaults apply
until they do.
Most apply at once; turning MCP on or off and stateless mode apply after a
restart.

| Setting | Default | Meaning |
| --- | --- | --- |
| Queries: rows per statement | `100` | Rows returned per statement; users may ask for more per tab, up to the limit below |
| Queries: most rows a user may ask for | `100000` | Most rows a user may ask one statement for; `0` means no limit |
| Queries: default time limit | `0` | Time limit of a run when the connection sets none; `0` means no limit. Users may pick one per tab and can always stop a run |
| Queries: time limit cap | `0` | Cap on any time limit, also on runs without one; `0` means no cap |
| Pools: open connections per pool | `5` | Default pool size per connection |
| Pools: idle connections kept per pool | `5` | Default idle connections kept per pool |
| Pools: connection lifetime | `1h` | Default lifetime of a pooled connection |
| Pools: unused connection stays open | `5m` | Default time an unused connection stays open |
| Pools: close unused pools after | `10m` | An idle pool to a database is closed after this time |
| Notebooks: simultaneous runs | `8` | Maximum simultaneous notebook runs per instance, foreground and background combined; excess requests return 429 |
| Notebooks: longest run | `30m` | Whole-notebook deadline, also for background runs; up to 7 days, 0 for no limit; cell and server query timeouts still apply |
| Notebooks: result budget per run | `16 MiB` | Total result budget of a notebook, including dependency results; SQL cells return at most 10,000 rows per statement and obey lower server limits |
| Notebooks: allow programs | off | Starlark programs as notebook cells |
| Connections: users may create their own | off | Users add their own connections under *Settings → My connections*; only the owner uses one. Turned off, they are kept but hidden and refused |
| Connections: also database files | off | Also let users open database files (SQLite, DuckDB) from the file directory for their own connections |
| MCP: serve the endpoint | on | Serve the MCP endpoint at `<base path>/mcp` |
| MCP: rows per statement | `200` | Rows returned to an agent per statement |
| MCP: longest text value | `2000` | Longer text values are shortened for agents |
| MCP: tables per schema overview | `100` | Tables described by one `dataport_schema_context` call |
| MCP: longest token lifetime | `90 days` | Longest lifetime of an access token, and of an OAuth sign-in before the client must sign in again; `0` allows tokens that never expire |
| MCP: exports to files | on | Agents may export whole results to files through one-time download links (`dataport_export`) |
| MCP: rows per export | `0` | Most rows one export writes; `0` means no limit |
| MCP: time limit of an export | `0` | Time limit of an export instead of the connection's; `0` keeps the connection's |
| MCP: stateless | off | No MCP sessions on the server, for replicas without sticky sessions; production writes are then refused |

## Replicas and cluster

Several dataport replicas can serve one installation. They share the
PostgreSQL store and the secret key; with the cluster turned on they also
share the target databases: each pool to a database is opened on **one
replica**, its owner, and the others forward their work there over QUIC
([alan](https://github.com/rakunlabs/alan)) and hand the result back. A
database sees one pool per connection however many replicas run, and open
manual transactions, cancels and the process list work from any replica.

```sh
DATAPORT_STORE_TYPE=postgres
DATAPORT_STORE_DSN='postgres://dataport:secret@db:5432/dataport'
DATAPORT_AUTH_SECRET_KEY='…'                 # the same on every replica
DATAPORT_CLUSTER_ENABLED=true
DATAPORT_CLUSTER_DNS_ADDR=dataport-headless.default.svc.cluster.local
DATAPORT_CLUSTER_REPLICAS=3
DATAPORT_CLUSTER_SECURITY_KEY='…'            # required; admits only replicas with this key
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `DATAPORT_CLUSTER_ENABLED` | `false` | Join the other replicas. Needs the PostgreSQL store |
| `DATAPORT_CLUSTER_DNS_ADDR` | | A name resolving to every replica, such as a Kubernetes headless service |
| `DATAPORT_CLUSTER_PORT` | `7946` | UDP port of the cluster, the same on every replica |
| `DATAPORT_CLUSTER_BIND_ADDR` | `0.0.0.0` | Address the cluster listens on |
| `DATAPORT_CLUSTER_REPLICAS` | `0` | Expected replicas, this one included. Owning a pool needs a majority; `0` turns the quorum off |
| `DATAPORT_CLUSTER_SECURITY_KEY` | | Required. Pre-shared key, the same on every replica; only replicas with it can join. The cluster does not start without it |
| `DATAPORT_CLUSTER_REFRESH_INTERVAL` | `30s` | How often the DNS name is resolved again to find new replicas |
| `DATAPORT_CLUSTER_NAME` | host name | Name of this replica in *Settings → Cluster* |

How it works:

- The first replica that needs a pool takes a cluster lock on it and opens it.
  The others ask who holds it and forward queries, metadata reads, edits,
  imports, data generation, documentation scans and process lists there.
  Exports stream back as they are written; transfers run on the owner of the
  target and read the source rows from the owner of the source.
- Requests carry the connection as the forwarding replica resolved it, after
  its access checks; the password travels encrypted with the shared secret
  key, inside the TLS 1.3 connection between replicas.
- When a pool closes (idle timeout, *Disconnect*, an edited connection) its
  owner gives the lock up, so the next use may open it elsewhere. When an
  owner stops, its locks are released and another replica takes the pool
  over on the next request; requests that were running on it fail with
  "try again", and its open manual transactions are rolled back by the
  database.
- Without a quorum a replica opens the pool itself rather than refusing work.
- *Settings → Cluster* lists the replicas with their address, version and
  uptime, the quorum and key status, and the pools each one holds with the
  sessions in use, running queries and open transactions. *Release* closes a
  pool on its owner and gives up its ownership.

`make build-cluster` and `make env PROFILE=cluster` start three replicas on
:8081, :8082 and :8083 sharing the sample PostgreSQL as their store (sign in
as `admin` / `change-me-now`).

## How access works

- Sign-in lifetimes are set by admins under **Settings → Sign-in**. A sign-in
  without *Remember me* ends 24 hours after signing in and its cookie ends
  with the browser. A remembered one stays while used: each visit extends it
  by 7 days, up to 30 days after signing in. Changes apply to open sessions
  from their next use.
- Connections are granted to users or groups, read-only or read-write.
  Read-write needs both the connection and a grant to allow it.
- Each run is one transaction. Read-only runs use a read-only transaction and
  only reading statements; everything else is rolled back. A failing statement
  rolls back the whole run. `BEGIN`/`COMMIT` in scripts are refused.
- A query tab can switch to a **manual transaction** (the *TX* button): its
  runs then share one transaction until the user presses *Commit* or
  *Rollback*. A failing statement keeps the transaction open; stopping a run,
  closing the tab or 30 minutes without use rolls it back. The choice is
  remembered for new tabs and survives a reload, and the open transaction
  too while the server holds it. It holds a pooled connection on the replica
  that owns the pool, so at most the pool size minus one can be open per
  connection.
  Commits and rollbacks are written to the query log.
- The account configured on the connection is the final limit: give it only
  the privileges users should have.
- A connection can instead let **each user sign in with their own database
  account**. Users enter their username and password the first time they open
  it; dataport checks them against the database and stores them encrypted for
  that user only. Each user then runs on their own pool, so the database's own
  privileges apply per person. Users change or forget their account from the
  key icon in the sidebar.
- Each connection has its own pool. The admin sets its limits (max open, max
  idle, lifetime, idle time) under "Connection pool"; empty fields use the
  server defaults. On own-account connections each user has a separate pool
  and may change these limits for themselves under "Details" when signing in;
  on shared-account connections they cannot.
- Every statement is written to the query log.

- Connections marked **production** ask the user to confirm every write after
  showing the exact SQL; the server refuses unconfirmed writes.
- On **every** connection, an `UPDATE` or `DELETE` without a `WHERE` of its
  own (one inside a subquery does not count) runs only once the user
  confirms it, as DBeaver and DataGrip ask; the dialog names the
  statements. The server checks it, so the SQL editor, notebooks and MCP
  agents all ask: a notebook shows the cell's exact SQL, an agent's client
  asks the user, and callers that cannot ask are refused. `WHERE true`
  states that every row is meant. Routine and trigger definitions, `ON
  DELETE CASCADE`, `SELECT … FOR UPDATE`, `ON CONFLICT DO UPDATE` and
  `MERGE` actions are not runs of their own and do not ask.
- A routine's `BEGIN … END` body (MySQL, MariaDB, SQLite, SQL Server,
  PostgreSQL's `BEGIN ATOMIC`) is one statement: the `;` inside it does
  not end the `CREATE`. Oracle PL/SQL blocks end at a line with `/`.
- Table tabs edit rows in place: changes stay pending until saved, can be
  previewed as SQL, and are applied in one transaction that fails as a whole
  if any update or delete does not hit exactly one row. Rows are found by
  the primary key. For a table without one, dataport asks for a **virtual
  key** instead of refusing, as DBeaver does: pick the columns that identify
  a row, starting from a unique index or all columns. NULL values in it are
  matched with `IS NULL`, and the one-row check still rolls back a save that
  would change more. The key is kept per table in the browser and can be
  changed from the toolbar.

## Workspace

The interface speaks English, German, Spanish, French, Dutch, Polish,
Russian, Turkish, Japanese, Korean and Chinese (Simplified and Traditional);
it follows the browser and can be changed from the
user menu or the sign-in page. Translations live in `_ui/src/lib/i18n`, one
file per language typed against `en.ts`, so a missing key fails the build.

The workspace follows DBX and DBeaver: a connection tree on the left, tabs on
the right. Administration (connections, users, groups, single sign-on, query
log) lives in the **Settings** tab (gear icon), next to personal settings;
non-admins only see the personal part.

**Query tabs**

- `Ctrl+Enter` and the Run button work as in DBX and DBeaver: a selection
  runs as it is, every statement in it in turn, each with a result of its
  own; without one, the statement under the cursor runs, the one a green
  frame outlines. A script of one statement runs whole wherever the cursor
  is; on a blank line between statements nothing runs. `Alt+X` (or the
  button beside Run) runs the whole script, and `Ctrl+\` runs into a new
  result tab instead of replacing the current one. Each statement has a run
  button in the gutter; it runs the selection instead when that covers part
  of the statement. A run stops at the first failing statement.
- Statements end with `;`, or, as DBeaver's "Blank line is statement
  delimiter" (Smart) does, at a blank line followed by a new statement
  (`SELECT`, `UPDATE`, `CREATE`…). Lines without a blank line between them
  are never split, and a blank line never splits a statement that goes on
  after it: inside brackets, strings, comments or a routine body, after a
  comma, an operator or a word like `AND` or `UNION`, or before the main
  query of a `WITH`, `EXPLAIN`, `INSERT … SELECT` or `CREATE … AS`, or the
  `SET` of an `UPDATE`. A fuzz test builds thousands of statements, puts a
  blank line between every two lines, and checks none is cut. The missing
  `;` is added before the script goes to the server. Settings → Editor
  turns the rule off; SQL Server scripts split at `;` only.
- After a run each statement's button shows how it went: a spinner while
  it runs, then a tick, or a cross whose tooltip holds the error. The mark
  goes when the statement is edited.
- `Ctrl+Shift+↑` / `Ctrl+Shift+↓` move to the previous or next statement and
  `Alt+S` selects the statement under the cursor.
- Variables are filled in in the browser before a run, so the query log
  sees the final SQL: `@set x = 1` then `@x`, `${x}`, `#{x}`, and optionally
  `:x`. Undeclared names are asked for. Settings → Editor turns the
  syntaxes on or off and shows a live preview.
- Editor settings (font, line height, tab size, vim mode, run buttons…) are
  kept in the browser.
- `Ctrl+Shift+F` (or the toolbar button) formats the selection, or the whole
  script, in the connection's dialect; placeholders and `@set` lines are kept
  as written. `Alt+Z` (or the toolbar button) turns line wrapping on and off.
- A right click in the editor opens Cut, Copy, Paste, Select all and a
  **Format** menu, as DBeaver's: Format SQL, **Make a delimited list…**,
  upper and lower case (`Ctrl+Shift+X` / `Ctrl+Shift+Y`, the word at the
  cursor without a selection), trimming spaces at both ends, the start or
  the end of the selected lines, line wrapping, and line or block comments
  (`Ctrl+/`, `Ctrl+Shift+/`). The delimited list splits the selection at new
  lines, tabs, commas or other characters, quotes each item (`'`, `"`, `` ` ``
  or none, quotes inside doubled), joins them and puts text around the whole:
  a column pasted from a sheet becomes `('a', 'b', 'c')`. It can keep each
  item once and wrap long lines, shows a live preview, and remembers the
  choices in the browser.
- **Explain** (`Ctrl+Shift+E`, or a statement's gutter menu) shows the
  execution plan of the selection or the statement under the cursor, as a
  result of its own. A dialog offers the options the database has: on
  PostgreSQL `ANALYZE`, `VERBOSE`, `COSTS`, `BUFFERS`, `TIMING`,
  `SETTINGS`, `WAL`, `SUMMARY` and text or JSON; on MySQL and MariaDB
  analyze and JSON; on Trino analyze and verbose; DuckDB analyze; Databricks
  `EXPLAIN FORMATTED`, or `EXTENDED` with verbose; ClickHouse verbose actions; SQL Server the estimated `SHOWPLAN` as text or XML;
  Oracle `DBMS_XPLAN`; SQLite `EXPLAIN QUERY PLAN`. A JSON plan of
  PostgreSQL shows as a tree with times, actual and estimated rows and the
  share of each step, the heaviest marked; text plans highlight costs,
  times and full scans. The choices are remembered.
  Analyze runs the statement and always rolls it back. On a read-only grant
  or a database without transactions only reading statements may be
  analyzed; on production an analyzed write asks for confirmation, as it
  holds locks and fires triggers while it runs. Plans are written to the
  query log.
- **Count all** in the result footer counts every row the query returns,
  not only the ones shown, as DBeaver's *Calculate total row count*. It runs
  `SELECT COUNT(*) FROM (<query>)` read-only, can be stopped while it runs,
  and a table tab keeps the count over pages while its filter stays.

**Table tabs**

- Rows are filtered with a WHERE and ORDER BY bar that completes column
  names; `Ctrl+Enter` or `F5` reloads.
- Cells are edited in place and rows added with *Add row*; changes stay
  pending until saved (see above). A new row goes below the selected row,
  or at the top when none is selected; the grid scrolls to it and opens the
  first cell to type into (one the database does not fill). Clones go
  below their rows. Empty cells of a new row say what the database will
  put there: `auto` for numbered and `computed` for generated columns,
  `default: now()` for a default, `NULL`, or `required` when the column
  needs a value. Untouched cells are left out of the INSERT, so the
  database applies its default; a row with every cell untouched is written
  with `DEFAULT VALUES`.
- A right click on a cell being edited offers values for its type: now or
  today for dates and timestamps (local time, with the offset where the
  type keeps one), the current time, a new UUID, true or false, `{}` and
  `[]` for JSON, an empty string for text, and on a new row *Back to the
  default*. They fill every selected row.
- The value panel on the right shows the selected cell; JSON shows as a
  tree that folds with +/−, keeps large integers exact and can be edited
  as text.
- *Structure* edits columns, indexes, foreign keys, triggers and comments.
  The changes become ALTER statements for the database, shown for review
  before they run. SQLite only adds, renames and drops columns; Trino and
  ODBC are read-only. *DDL* shows the CREATE statement; on PostgreSQL also
  the owner, comments and triggers, as pg_dump writes them.
- *Export* downloads CSV or JSON or copies CSV, TSV, JSON, Markdown or
  INSERT statements of the rows shown.

**The tree**

Right-click menus open tables, show their DDL, write SELECT/INSERT/UPDATE
templates, and under *More* truncate, empty (`DELETE`) or drop a table.
Objects of a schema are grouped by kind (tables, views, procedures,
functions, sequences…); routines and sequences open with their source, and
a schema opens as an ER diagram. Every statement a menu writes is
shown for review (run, open in editor, cancel) before it runs.

**Documentation** (right-click a schema or table → *Documentation*)

A schema report in the manner of [SchemaSpy](https://schemaspy.org), built
in and working on every database: an overview with counts and the largest
and most referenced tables; every table and column with types, defaults,
keys and comments; the relationships; estimated row counts from the
database's statistics; and a page per table with what it references, what
references it, its indexes and a view's definition. A partitioned table is
documented once, with its partition key and count and rows summed over its
partitions, and the indexes made on its partitions one by one (on how many
of them); its partitions are not listed. It reads the catalog, as the
signed-in user, and no table data except the rows of the tables an admin
lists for the connection under *Settings → Documentation* (*Show the rows of
these tables*: `schema.table` or a table name, `*` as wildcard), such as code
tables whose values other columns hold. Only tables of at most 50 rows and 6
columns are read, without binary and JSON columns. Changing the list
rebuilds the connection's saved documentation, so rows of a table no longer
listed disappear, also from the search push. Indexes show their
method where it is not B-tree and the predicate of a partial index; a
partial unique index is not offered as an upsert target. On PostgreSQL a
trigger comes with the source of the function it runs, without trailing
spaces and blank runs, cut after 3000 characters with a note of what was
left out.

It also lists SchemaSpy's anomalies: tables without a primary key, foreign
keys without an index, implied relationships (`customer_id` next to
`customers.id`, or `payment_method` next to `payment_method.payment_method`,
with no foreign key), tables with no relationships, single
column tables, nullable unique columns, defaults of the text `'null'`,
numbered columns (`phone1`, `phone2`), duplicate indexes and foreign keys
declared twice. Where one statement fixes it (a missing index, an implied
foreign key, a duplicate index or foreign key) *Write the fix* opens it in an editor. *Download HTML* saves the
whole report, diagram included, as one file to share. *Diagram* on a
documentation page draws the ER diagram from the saved documentation, not
the live catalog, so whoever may read the documentation sees it, also
without a database account of their own.

The first read saves a documentation snapshot in the application store;
subsequent UI and MCP reads use it rather than scanning the target database
again. On a connection that signs every user in with its one database
account, all its users see the same catalog, so they share one snapshot per
schema: whoever builds or refreshes it updates it for everyone. Where users
sign in with their own accounts, snapshots are kept per user, as accounts
may see different tables. Snapshots (including triggers) survive restarts and
are invalidated when the connection or saved database identity changes.
Current access is checked on every read.

*Refresh now* rebuilds the snapshot. Scheduled refreshes use one server-wide
cron schedule, powered by [hardloop](https://github.com/rakunlabs/hardloop),
that admins edit under *Settings → Documentation*: a *Scheduled refresh*
switch turns it on or off (keeping the expression), and *Refresh all now*
rebuilds every saved snapshot at once, with progress and an estimated finish
time. Users keep seeing the previous document until its new one is ready.
The schedule defaults to midnight
(`0 0 * * *`, server time) and rebuilds every saved snapshot: a user's own
with their current access, a shared one with the connection's account. Use
`@hourly`, or e.g. `CRON_TZ=Europe/Istanbul 0 3 * * *` for 03:00 Istanbul
time daily. The minimum interval is one minute. Day-of-month and weekday
restrictions use AND, not traditional cron's OR. The UI shows the snapshot
date, next run, refresh-in-progress and failure status. MCP outputs also
state the snapshot date and that it is not live.

A run missed while the server was down happens once at startup, not once per
missed occurrence. A schedule saved on one replica reaches the others within
a minute. Jobs run
sequentially per instance; persisted, expiring leases prevent manual and
scheduled refreshes from overlapping across replicas, with fenced writes.
On failure the last successful document stays available with a warning;
no partial replacement is published. A metadata scan is capped at 90 seconds
and 300 tables. All replicas need the same application store and encryption
key. Protect store backups: documentation contains schema details, comments
and definitions, though no table rows or connection passwords.

**Using a connection read-only by choice**

A user who may write on a connection can use it read-only for themselves:
*Use read-only* in the connection's menu, or a click on the **RW** pill of a
query tab. It holds in the workspace, notebooks and MCP, survives signing
out, and is undone the same way (*Allow writes again*, or the **RO** pill).
Turning it on rolls back the tab's open transaction; a transaction left open
elsewhere can only be rolled back, not committed.

**Documentation for everyone**

Under *Settings → Documentation → Documentation for everyone*, admins turn
documentation on per connection. The server then builds it right away for
every schema chosen, and again on every scheduled or manual *Refresh all*.
New schemas are picked up and schemas that are no longer chosen are
dropped. You don't have to open each schema by hand. Choose *Every schema,
except those below* or *Only these schemas*, then list schemas to leave out.
Names are separated by commas, and globs such as `tmp_*` work, ignoring
case. *Show schemas* lists every schema the account sees with a checkbox:
ticking or unticking one writes its name into the fields, keeping any
patterns there. A filter box with *Tick shown* / *Untick shown* handles
many schemas at once, e.g. everything starting with `tmp_`. A schema left
out by a pattern can only be ticked again after editing that pattern. At
most 500 schemas are documented per connection.

*Close the unticked schemas to documentation* goes further: nobody builds
or reads documentation of those schemas, in the UI, through MCP or in the
search push. Their saved documentation, including users' own copies, is
removed, and the documentation page no longer lists them. This also works
while documentation for everyone is off, so you can close some schemas
without building the rest for everyone. With it off, unticked schemas are
only left out of the shared build; users who may build documentation can
still build their own copy.

Every user who may open the connection reads this documentation. They don't
build it, and they don't need a database account of their own. Only
admins and groups that may build documentation can refresh it. Schemas that
are left out fall back to each user's own documentation.

The catalog is read with the connection's account, or with a
*documentation account* (username and password) saved there. The password
is stored encrypted and never shown. A connection where every user signs
in with their own account requires a documentation account. Pick an
account that can see only what should be documented. Changing the account
or the connection invalidates the documentation and builds it again.
Notebook-only and personal connections can't be documented this way.

Otherwise, a user who may build documentation reads a schema that someone
else built with the same connection and database account, rather than
building their own copy. *Refresh now* still rebuilds it.

**Who may build documentation**

Under *Settings → Documentation → Who may build documentation* (or per group,
in the group dialog's *May use* boxes), admins can limit building and
refreshing documentation to admins and some groups; by default every user
may. Users outside those groups read, without refreshing it, the newest
snapshot someone built with the same connection and database account. On a
connection where everyone uses a shared account, that is one snapshot for
all of them. On an own-account connection each user has their own account,
so nobody else's snapshot is shown, and the schema stays unbuilt until an
admin lets the user build. The schedule no longer refreshes snapshots of
users who may not build. The same group boxes also choose who may use
notebooks while notebooks are limited to groups.

**Pushing documentation to a search index**

Under *Settings → Documentation → Push to a search index*, admins can copy
saved documentation into a `push` collection of a search service such as
[krabby](https://github.com/rytsh/krabby). Agents then find tables there with
the service's full-text and vector search. Each table or view becomes one
Markdown item (columns, keys, ready JOIN clauses, indexes, triggers, a view's
definition, design notes and related tables), and each schema gets an
overview item. A table item starts with its qualified name
(`# schema.table`); the overview groups the tables by the keys that join
them and by name prefix, and draws the joins as a Mermaid ER diagram.
Item ids are `dataport/<connection id>/<schema>/<table>` and
`dataport/<connection id>/<schema>/_schema`; the connection name is set as
the item's team so searches can be filtered by it.

The admin picks each connection, the user whose access documents it and,
optionally, its schemas. Left empty, a connection documented for everyone
pushes every schema chosen there (as built for everyone); any other
connection pushes its default schema. Personal connections
cannot be chosen. The push reads the saved snapshot, building it
first if there is none. It runs after every scheduled or manual *Refresh all*
and after documentation for everyone is built when its settings are saved;
*Push now* sends every item again. When nothing changed since the last
complete push, the search service is not contacted at all. Otherwise only items whose content
changed are sent, and items that are no longer documented are pruned. If any
connection fails, nothing is pruned and that connection's items stay as they
were. The collection is created when missing.

An optional *collection description* replaces the default one; agents read
it to decide whether to search the collection, so say which databases it
holds and which services or repositories use them. It is sent again
whenever it changes. *Notes* per connection, for one schema or for all of
them, tell what a schema is for, such as the repository that owns it; they
are written into the overview and into every table item of the schema, so a
table found alone still names its owner.

The protocol is krabby's push source API, so any service that answers these
requests can be the target:

```text
GET    {url}/api/v1/sources/{collection}              -> {"source":{"type":"push","page_count":n}}, 404 when missing
POST   {url}/api/v1/sources                           {"name","type":"push","description"}
PUT    {url}/api/v1/sources/{collection}              {"description"}, when it differs
POST   {url}/api/v1/sources/{collection}/items        {"items":[{id,title,content_type,content,teams,updated_at}]}, at most 20
POST   {url}/api/v1/sources/{collection}/items/prune  {"keep":[ids]} -> {"removed":n}
DELETE {url}/api/v1/sources/{collection}/items?id=    when nothing is kept
```

An optional token is sent as `Authorization: Bearer`, for the service or a
proxy in front of it; it is stored encrypted. Such services often have no
access control of their own, so everything pushed can be read by anyone who
reaches the service.

**Connection tools** (right-click a connection)

- *Disconnect* closes the connection's pool; shared pools only drop their
  idle connections.
- *Processes* lists the sessions of the database and kills one: PostgreSQL,
  MySQL/MariaDB, SQL Server, Oracle, ClickHouse and Trino.
- *Users & privileges* lists the database's accounts and their grants, and
  creates, changes or drops them.
- *Export* streams tables from the server as CSV, JSON or SQL (structure
  and/or data), several tables as a zip; the row limit does not apply.
- *Import* loads a CSV or JSON file into a new or existing table, in batches
  that each run in one transaction.
- *Data transfer* copies tables to another connection, also across database
  types, mapping column types; each table is one transaction on the target.
  Indexes and foreign keys are not copied.
- *Generate test data* (on a table) fills it with made-up rows: names,
  emails, addresses, numbers, dates and more, guessed per column from its
  name and type and changeable before the run, with a live preview. Foreign
  keys pick existing values of the referenced table; identity, computed and
  defaulted columns are left to the database. A column can also take a list,
  a constant, a sequence or a mugo template such as
  `{{ .row.first_name | lower }}@example.com` (`fake "email"`, `randInt` and
  `oneOf` make values). A seed makes the same rows again. A data language
  (any of faker.js's, such as Türkçe or 日本語) turns names, places, phone
  numbers, companies and text into that language; the browser makes those
  values with faker.js, so this is in the UI only. Agents have the
  same tool as `dataport_generate_rows`, in English.

Tools that write need a read-write grant and follow the production rules.

## Notebooks and SQL endpoints

Open **Notebooks** in the top bar, then **New notebook**, or use **Create
notebook** in a query tab. Notebooks are stored on the server (SQLite or
PostgreSQL), separately from saved queries. Each starts private.

### Cells and dependencies

Each cell has its own connection, description, unique path, SQL, row limit
and timeout. Cells can be reordered with the up/down controls, duplicated,
collapsed or disabled. **Show output** controls the returned result; it does
not stop dependent cells from using it. The existing result grid and CSV/JSON
export work on notebook results too.

Save before running. **Run all** uses enabled cells; **Run cell** runs that
cell and its dependencies. Dependencies are cell paths under **Cell
settings**. They run in a stable topological order, once per run, including
nested dependencies. Missing, cyclic and disabled dependencies are refused.
Dependency cells must be read-only, not write, transfer or HTTP sink cells.
Only the final row-producing statement of a dependency supplies its value.
Results are capped; a dependency can therefore see a partial result when its
query exceeds the row limit. Use narrow queries rather than relying on an
unbounded dependency result.

Cells are read-only by default. **Allow writes** is an explicit opt-in and
still requires a writable database grant. **Each cell is a separate
transaction**, not a transaction for the whole notebook: if a later cell
fails or is cancelled, earlier committed writes remain. Databases without
transactions retain their usual engine limitations. A failed run is never
automatically replayed.

### Parameters and safe SQL templates

Declare inputs under **Parameters** with a name, type (`string`, `number`,
`boolean`, `json`), required flag and optional JSON default. Test input is a
JSON object. Unknown inputs and wrong types are refused. Defaults are JSON:
write `"active"`, not `active`, for a string. Local drafts and test input are
kept in the signed-in user's browser storage; do not use them for secrets.

Enable **SQL template** on a cell to use Go template control flow and bound
values. For example, a cell with path `customers`:

```sql
SELECT id, name FROM customers
WHERE status = {{ param .data.status }};
```

A second cell depending on `customers` can use:

```sql
SELECT * FROM orders
WHERE customer_id = {{ param (index .cells.customers 0).id }};
```

Do **not** put quotes around `{{ param ... }}`. It becomes a native driver
placeholder (`?`, `$1`, `@p1`, etc.), and the value is bound separately, never
interpolated into SQL. Parameterized cells must contain one statement.
Identifiers (table, schema and column names) must be static SQL; dynamic
`ident` interpolation is deliberately unavailable, including inside quoted
SQL or comments. `if`, `with`, and a single level of `range` over an array
or object are supported. Output actions must end with `param`. Rendering is
cancellation-aware and capped at 10,000 iterations; integer ranges are
refused. Inputs are bounded to 10,000 values and 20 levels of nesting; SQL
and rendered SQL are limited to 1 MiB.

#### mugo functions

Templates use [mugo](https://rytsh.github.io/mugo/functions/reference.html)
functions, as Saz does, limited to those that cannot reach the server and
whose output stays proportional to their input. Shape a value, then bind it:

```sql
SELECT * FROM customers
WHERE name = {{ .data.name | trim | upper | param }}
  AND id = {{ param (cast.ToInt .data.id) }}
  AND tags = {{ param (.data.tags | sortAlpha | join ",") }};
```

Available:

- **strings:** `trim`, `trimAll`, `trimPrefix`, `trimSuffix`, `upper`,
  `lower`, `title`, `untitle`, `substr`, `trunc`, `abbrev`, `abbrevboth`,
  `nospace`, `initials`, `swapcase`, `snakecase`, `camelcase`, `kebabcase`,
  `contains`, `hasPrefix`, `hasSuffix`, `quote`, `squote`, `cat`, `plural`,
  `toString`, `splitList`, `join`, `sortAlpha`, `replace`, `regexMatch`,
  `regexFind`, `regexFindAll`, `regexSplit`;
- **numbers:** `atoi`, `int`, `int64`, `float64`, `add`, `add1`, `sub`,
  `mul`, `div`, `mod`, `max`, `min`, `addf`, `add1f`, `subf`, `mulf`, `divf`,
  `maxf`, `minf`, `round`, `floor`, `ceil`;
- **defaults and logic:** `default`, `empty`, `coalesce`, `ternary`, `all`,
  `any`, `compact`;
- **data:** `list`, `dict`, `get`, `hasKey`, `keys`, `values`, `pick`,
  `omit`, `dig`, `first`, `last`, `rest`, `initial`, `reverse`, `has`;
- **JSON and encoding:** `toJson`, `toRawJson`, `fromJson`, `b64enc`,
  `b64dec`, `b32enc`, `b32dec`, `sha1sum`, `sha256sum`, `sha512sum`,
  `adler32sum`;
- **dates:** `now`, `date`, `dateInZone`, `toDate`, `mustToDate`,
  `unixEpoch`, `duration`, `durationRound`, `dateModify`, `ago`, `uuidv4`;
- **mugo namespaces:** `cast.ToBool`, `ToFloat64`, `ToInt`, `ToInt64`,
  `ToString`, `ToSlice`, `ToStringSlice`, `ToStringMap`, `ToIntSlice`,
  `ToDuration`, `StringToDate`; `codec.JsonDecode`, `JsonEncode`,
  `ByteToString`, `StringToByte`; `crypto.Base64`, `Base64Decode`, `MD5`,
  `SHA1`, `SHA256`, `FNV32a`, `HMAC`, `JwtParseUnverified`; `time.Now`,
  `RFC3339`, `Format`, `UTC`, `AddDuration`, `Duration`, `AddDate`;
- **Go built-ins:** `index`, `len`, `slice`, `eq`, `ne`, `lt`, `le`, `gt`,
  `ge`, `and`, `or`, `not`.

Not available: functions that read the environment, files or network or
run commands (`env`, `expandenv`, `getHostByName`, `exec`, `file`, `os`,
`execTemplate`); functions whose output a small input can blow up (`repeat`,
`until`, `untilStep`, `seq`, `indent`, `wrap`, `printf`, `randBytes`, key
and certificate generation, `bcrypt`); and mugo's `math` namespace, whose
arbitrary-precision decimals turn `"1e999999999"` into a billion digits; use
the integer and float functions above instead. Namespaces work only as
`namespace.Method`, not as values. Missing keys are errors: for optional
inputs use `get .data "key" | default "x"` or declare a parameter default.
`param` binds strings, numbers, booleans, dates and byte strings; exact
decimals stay text, so the database converts them without rounding.

**Preview writes** runs read-only cells and renders write cells without
executing them. Production SQL writes in the workspace first show this
preview. Approval is bound to the connection, exact SQL and parameter values;
dependencies are read again when the real run starts, and changed values
require another review. Preview reads and actual reads are not a shared
database snapshot. Inspect the partial-success warning before manually
retrying a run.

### Sharing and publishing

Notebooks are shared work. By default every user who may use notebooks
sees every notebook and can view, run and edit it; the notebook list shows
each one's owner. An administrator can change this under *Server settings →
Who may use notebooks → Notebook visibility*:

- **Shared** (default): no one keeps a notebook to themselves; there is no
  Sharing tab.
- **Private**: owners share notebooks one by one. A new notebook still
  starts shared with everyone to edit, except one an agent creates through
  MCP with `private: true`, which starts shared with nobody; its owner
  changes that under **Sharing**.

With private notebooks, the owner or an administrator can share with
everyone, users or groups:

- **View**: read the notebook;
- **View and run**: also execute it;
- **View, run and edit**: also save changes.

Only the owner or an administrator can change sharing, delete or publish.
Notebook sharing never grants database access. All source and target grants
are checked before running, and again before each cell. Own-account
connections use the caller's saved database identity, not the author's.
Saving uses optimistic version checks so two editors cannot silently
overwrite one another. Running or previewing also requires the version
currently displayed: a newer saved draft causes a reload-required error,
never silent execution of unseen SQL.

Under **Endpoint**, publish a saved version. The endpoint runs an immutable
snapshot of that document; saving a draft does not change it. Publish again
to replace the snapshot, or **Unpublish** to disable it. A published path
cannot be renamed until it is unpublished.

Published endpoints require a personal access token as a bearer token;
browser session cookies alone do not work. Create a token under **Settings →
MCP access**. The token's owner needs notebook execution permission and all
the database grants. A single-connection token cannot run a plan using
another connection. Tokens are rechecked on each request and between cells.
GET and QUERY runs are read-only. POST may write only
with a write-capable token, writable grants and *write* agent access for the
token's owner. Nobody can confirm there, so writes to production, an UPDATE or
DELETE without WHERE and a transfer that empties its target are refused, unless
an administrator turned on *Published endpoints may write to production and empty
tables without confirmation* on that connection. It then holds for every
published notebook whose caller may write there.

```sh
curl -X POST 'https://dataport.example.com/api/v1/run/customer-report' \
  -H 'Authorization: Bearer dpt_…' \
  -H 'Content-Type: application/json' \
  --data '{"status":"active"}'

# Run one published cell and its dependencies:
curl 'https://dataport.example.com/api/v1/run/customer-report/customers?status=active' \
  -H 'Authorization: Bearer dpt_…'

# QUERY: input in the body like POST, read-only like GET:
curl -X QUERY 'https://dataport.example.com/api/v1/run/customer-report' \
  -H 'Authorization: Bearer dpt_…' \
  -H 'Content-Type: application/json' \
  --data '{"ids":[1,2,3]}'
```

These paths are relative to the configured server base path. GET input uses
query parameters; non-string parameters use JSON syntax. POST and QUERY
input is the JSON object itself, not a wrapper containing `data`. QUERY
suits long inputs that do not fit in a URL; a plan with write cells is
refused under QUERY as under GET. Responses contain a run
ID, status, duration, and per-cell typed engine results for cells with output
enabled. A failed run returns its partial results with HTTP 422; an
unconfirmed workspace production write uses HTTP 409.

### Background work and history

**Run in background** starts a saved notebook and returns a run ID without
waiting for completion. **Run history** shows cell status/timings and lets
the initiating user or an administrator stop a run. History is private to
the caller, except that administrators can inspect all runs of a notebook
they can open. It records metadata, not input values or result rows;
**background results cannot be downloaded later**. Use a foreground run for
results or a transfer cell for a persistent destination.

Runs maintain a heartbeat in the shared store. Cancellation requests work
across replicas through the store, normally within one second. Abandoned
workers are marked failed after their two-minute lease expires; terminal
states cannot be overwritten by a late worker. Runs are not automatically
resumed after a crash. Completed history is kept for 14 days. All replicas
need the same store and secret key. A cancellation stops further work; it
does not undo already committed cells.

### Schedules

**Notebooks → Schedules** lists cron schedules in one table: name, notebook,
cron expression, version, next and last run. A notebook may have several
schedules, e.g. hourly with one set of parameter values and nightly with
another. Anyone who may run a notebook can schedule it; users see their own
schedules and administrators see all of them, with the user each one runs as.

A schedule runs the notebook in the background as the user who saved it,
with that user's access at run time. It runs the published snapshot, or the
saved draft when *Run the published version* is off, with the stored
parameter values (a JSON object). Expressions are the same as the
documentation schedule's (`0 6 * * *`, `@hourly`,
`CRON_TZ=Europe/Istanbul 0 3 * * 1-5`; minimum interval one minute). The form
lists the next five runs while the expression is written, in the schedule's
time zone and, where it differs, in yours.
Nobody is there to confirm, so production writes are refused, as on published
endpoints, unless an administrator allows them on the connection (below). An UPDATE or DELETE
without WHERE and a transfer that empties its target need *May empty tables*
on the schedule, on production besides the permission of the connection. Runs appear in the
notebook's run history with source `schedule`; results are not kept, so use
a transfer cell to store them. **Run now** starts a schedule outside its
times.

Each scheduled time runs once across replicas: the replica that claims it in
the store runs it. A time missed while every replica was down runs once when
one comes back. A time is skipped while the run before it still goes, so two
never empty and fill the same table at once; the first skip is reported. A new, changed or re-enabled schedule starts from its next
time. A run that cannot start (notebook not published, access revoked, too
many runs) shows its reason in *Last run*. Deleting a notebook deletes its
schedules.

*Try again after a failure* runs the notebook again, up to ten times, the chosen
minutes later, from its first cell. Use it where repeating the writes does no
harm, such as a transfer that empties its target. Only the last failure is
reported. No attempt is made when the schedule's next time comes sooner, when
the run was refused (access, a production write) or stopped by a user, or for
*Run now*.

**Why a run failed.** The run history shows the errors of the cells to who ran
the notebook and to administrators; for others it keeps only the state. They
are stored encrypted and deleted with the run after 14 days.

**Production.** A schedule may write to a production database or HTTP API, also
with a transfer cell, only when an administrator turned on *Schedules may write
without confirmation* on that connection. It then holds for every schedule whose
user may write there, so give write access with care, or to a service user. It
applies to schedules alone; published endpoints have a permission of their own.

**Nothing completed for too long.** *Tell when no run completed for* a number of
hours reports a schedule without a success, whatever the reason: failures,
skipped times, a refused start. It counts from the last success, or from when
the schedule was turned on or changed, and tells once until a run completes.
The hours must exceed the longest pause of the cron expression, such as 73 for
weekdays at the same hour. The server checks this itself: while it is down
nobody is told, only once it is back.

**Service users.** An administrator can create a *service user* under
**Users**: it cannot sign in, and gets connections and groups like any other
user. An administrator then chooses it under *Runs as* and approves the
published version it runs. A version published later does not run until an
administrator approves it, so editing a notebook never lends anyone the
service user's access. The service user needs access to the notebook and its
connections.

**Failure notifications.** Under *Server settings → Failure notifications* an
administrator sets a webhook, email or both for scheduled runs that fail, stop
or do not start. Email goes over SMTP or the
[Nightmail](https://nightmail.dev/docs) HTTP API, with the state of each cell
as an optional attachment. A schedule can name more email recipients. The
webhook receives JSON with `event` (`notebook.schedule.failed` or
`notebook.schedule.overdue`), `text`, `schedule`, `notebook`, `run_as`
and `run`. Messages carry no SQL, rows, parameter values or database errors.
Runs a user stopped are not reported. A run lost with its server is, once
another one or a restart notices.

A schedule can also email its own recipients when a run completes, and word
its emails under *Email text*. Subject and text are Go templates with the
functions of SQL templates; an empty one sends the standard text:

```
{{ .schedule.name }} failed at {{ .time }}: {{ .run.error }}
{{ range .run.cells }}{{ if ne .status "completed" }}
- {{ .path }} ({{ .connection }}): {{ .status }}, {{ .rows }} rows
{{ end }}{{ end }}
Day: {{ .inputs.day }}
```

- `.notebook.name`, `.notebook.path`, `.schedule.name`, `.schedule.cron`,
  `.run_as`, `.time` (in the schedule's time zone), `.url`, `.instance`, `.ok`, `.attempts`;
- `.inputs` are the parameter values, which the standard email leaves out;
- `.run.id`, `.run.status`, `.run.error`, `.run.duration_ms` and `.run.cells`,
  each with `path`, `connection`, `status`, `error`, `rows`, `duration_ms`,
  `requests`, `failed_requests` and `called_by`. A run that did not start has
  no cells. Errors stay general; the database's own message is not in them.

With *The text is HTML* the email is sent as HTML, with the standard text beside
it for readers that show none. Printed values are escaped, so data cannot change
the markup, and HTML comments are left out. Mail programs ignore scripts and
often `<style>`, so use tables and inline styles:

```html
<h2 style="color:#c00">{{ .notebook.name }} failed</h2>
<table border="1" cellpadding="6">
{{ range .run.cells }}<tr><td>{{ .path }}</td><td>{{ .status }}</td><td>{{ .rows }}</td></tr>
{{ end }}</table>
```

Saving tries the templates on a made-up run and refuses one that fails. If one
fails later, the standard email goes out instead. *Send test email* sends the
form as it stands. The failure email also goes to the server's recipients in
these words; the one for completed runs only to the schedule's. A user who is
not an administrator can use own words only for recipients allowed for
programs, or the server's own.

**An external job instead.** A job can also call the published endpoint with
`POST`. It needs an access token, and the token's user needs the grants;
production writes need the connection's permission for endpoints.

### Transfer cells

Enable **Transfer SQL result** to stream a cell's read-only source query into
an existing table on another connection, without materializing the whole
dataset in the browser. Source query row limits do not restrict a transfer.
Choose the target, schema, table and batch size (1–500, further limited by
driver parameter limits). Optional **Empty target first** uses `DELETE`
inside the target transaction.

Mappings select/rename columns, read the source value as string/number/date
(**Read as**, applied before the value template, so a date template can use
`{{ .Year }}`), preserve values or convert to string/number/date, enforce nullable handling, decode ISO-8859-1 bytes, and
apply a value template. Value templates use the same mugo functions as SQL
templates, with the source value at `.`, for example `{{ . | trim | upper }}`;
they print the value directly, but cannot loop or call templates. No mappings
keeps all columns.
The source account may be read-only; the target needs a writable grant.
The target must support transactions. On production the transfer asks first, as
any production write does. It may be
the source connection itself, when its pool holds at least two connections;
SQLite and DuckDB cannot read and write one file at once, so use
`INSERT … SELECT` in a write cell there. A target failure rolls back that cell's target
transaction, including its optional DELETE. It does not roll back earlier
notebook cells.

**Skip failed rows** is optional and supported on PostgreSQL, MySQL, MariaDB
and SQLite targets. Either list error texts (a row is skipped when its
insert error contains one of them) or skip **on any row error**; errors of
the session, such as a missing table, a lost connection or a missing
permission, still stop the transfer. A failed batch is rolled back to a
savepoint and retried row by row, so valid neighbours are retained. An
unmatched error or any savepoint-control failure aborts the transfer.
**Stop after skipped rows** rolls everything back once more rows than that
were skipped, which usually means a wrong mapping. The result reports
inserted and skipped rows, and lists the first 100 skipped rows with their
error and values.

**Rows to write** may come *from the program* instead of this cell's SQL: a
program cell then calls the transfer with `ctx.run("name", rows=[...])`. Every
call is one transaction. *Empty target first* empties the table at the first
call of a run and the later ones add to it, so a run that fails halfway leaves
part of the new rows. Values are turned into the types of the target columns;
`None` is `NULL`, and a column no row has is left to its default.

### HTTP APIs: send, read and compare

A notebook can load data into a service that must be written through its
API, in one run and without the data leaving dataport.

An administrator adds the API as a connection of type **HTTP API**: the base
URL, the account and the **allowed requests**, one rule per line:

```
POST /v1/hierarchies/*/bulk-import
GET /v1/hierarchies/*/*
POST /v1/hierarchies/*/*/*/terminate
```

`*` stands for one path segment and a final `**` for any that follow. A cell
names a path below that URL, never an address; other requests are refused and
redirects are not followed. With a username, basic authentication is used. A
password alone is sent as a bearer token, or in the *authentication header*
named on the connection, and cells cannot set that header. Sharing, read-only,
production and MCP access work as for databases: sending needs a writable
grant. Users cannot add HTTP APIs of their own.

The **cell type** then offers:

- **Send to HTTP API** (sink): sends the rows of the cell's SQL, or of another
  read-only cell, as JSON.
- **Read from HTTP API** (source): a GET request whose rows later cells read as
  `.cells.<path>`. *List in the answer* is the path of the list, such as
  `data.items`. **Paging** reads the whole list: by the next page's address in
  the answer, the `Link` header, a cursor, a page number or an offset. With a
  number, pages are read until one is empty; put the page size into the path.
  Next pages stay on the connection's address and allowed requests. *Total in
  the answer* names the API's own count, and the cell fails when it read
  another number of rows. Up to 1,000 pages within the notebook's result budget
  are read; past that the cell fails rather than return a part.
- **Compare two cells**: the rows of one cell whose key columns another cell
  lacks. Values compare as text, so `7` equals `"7"`.
- **Check the number of rows**: stops the run when a cell has fewer or more
  rows than allowed. It passes the rows on: a cell that takes them from the
  check cannot run without it, also when run alone.
- **Program**: a small Starlark program, described below.

A cell marked **Only when called** is left out of *Run all*, schedules and
endpoint runs of the whole notebook. It is for trying things out with *Run
cell*, for cells that need its rows, and for programs that run it.

Rows can also travel as **CSV** instead of JSON: a sink sends a file with a
header line and the chosen columns, and a source reads one, where every value
is text. This is how files reach a file service that speaks HTTP.

**Add cell** also has two templates: *Load a table into an API* and *Sync with
an API*, which reads both sides, compares them, checks the number of rows and
removes the extra ones. Adjust the SQL, paths and keys before running.

#### Programs

An administrator turns programs on under *Server limits → Notebooks*. They are
written in [Starlark](https://github.com/google/starlark-go/blob/master/doc/spec.md),
which reads like Python but has no imports, classes, `while` or `try`. A
program defines `run(ctx)` and returns rows (a list of dicts) or nothing:

```python
def run(ctx):
    nodes = [
        {"id": n["id"], "name": n["name"].strip()}
        for n in ctx.cells["nodes"] if n["active"]
    ]
    res = ctx.run("push", data={"dry_run": False}, rows=nodes)
    if not res.ok:
        fail("push: " + res.error)
    ctx.email(to=["ops@example.com"], subject="Nodes loaded",
              text="%d rows" % res.count,
              attachments={"nodes.csv": csv.encode(nodes)})
```

- `ctx.cells[name]` holds the rows of a cell chosen under *Reads*, which ran
  before the program. `ctx.data` holds the parameters, `ctx.user` the username.
- `ctx.run(name, data, rows)` runs a cell chosen under *May run*, together with
  the cells it needs, each time anew. `data` replaces parameters for that call.
  `rows` go to a transfer or an HTTP sink, usually one whose rows come *from the
  program*; if a sink takes its rows from a check, they must pass that check. The result has
  `ok`, `error`, `rows` and `count`; for a sink, `rows` lists its requests with
  their status and answer; for a transfer, `count` is the rows written and `rows`
  the skipped ones. A refused cell does not end the program.
- `ctx.batches(name, size=1000, data={...}, group_by=None)` loops over the rows of a SQL cell
  chosen under *May run*, `size` at a time, while the database still reads them.
  Only one batch is held in memory, and the server's row limit does not apply,
  as in a transfer:

  ```python
  for rows in ctx.batches("source", size=1000):
      res = ctx.run("push", rows=[{"id": r["id"]} for r in rows])
      if not res.ok:
          fail(res.error)
  ```

  The query keeps one connection of the pool open during the loop, so the pool
  needs at least two, and a query time limit counts for the whole loop. A read
  that fails ends the program; batches already sent stay.

  `group_by="client_node"` never splits rows with the same value of that column
  over two batches, which may then be smaller than `size`. Order the query by
  the column: a group that comes back later, or one larger than `size`, ends
  the program. A sink splits what it is given by its own *Batch*, so set that to
  at least `size`.
- `ctx.state` is a dict for values of your own that the notebook remembers between
  runs. It is saved when the whole run completes, or at once by
  `ctx.save_state()`; a previewed run saves nothing. All programs and schedules
  of the notebook share it, so give schedules with other parameters keys of
  their own. Runs that change the same key at once do not overwrite each other:
  the later one fails. Whoever may edit the notebook sees and changes the values
  under *Parameters*. They are stored encrypted, up to 1 MiB.
- `ctx.email(to, subject, text, attachments, html)` needs *May send email*, the email
  settings under *Failure notifications*, and recipients an administrator
  allows there, as addresses or `@example.com`. Attachments are text files
  (CSV, JSON, TXT, MD, XML); only the email service limits their size
  (Nightmail takes 25 MiB per email). `html` sends the message as HTML, beside
  `text` if given. Wrap values in it with `html.escape(value)`.
- `csv`, `json`, `regex`, `math` and `time` are available. `time.now()` is the
  start of the run. `print` shows under the result and in the run history, also
  while the run goes and for schedules, to who ran it and administrators; the
  last 64 KiB are kept. `fail` stops the run.
- Large whole numbers stay exact. Decimals a float would change arrive as text.

**Only new rows.** Usually nothing has to be remembered: ask the target how far
it is. A cell `last` on the target connection reads
`SELECT COALESCE(MAX(id), 0) AS id FROM target_table`, and the source cell, a
template that depends on `last`, goes on from there:

```sql
SELECT id, name FROM my_table
WHERE id > {{ param (index .cells.last 0).id }} ORDER BY id
```

`ctx.batches` and `ctx.run` run `last` first by themselves. Any column that grows
does, such as a time of change.

A program reaches nothing else: no network, files or connections of its own.
The cells it runs keep their own rules, allowed paths and grants, and changing a
program takes write access to what those cells write to. The number of
cells and emails is not limited: a program ends with the longest run set under
*Server limits*, or the cell's own timeout. Its memory has no limit either, so
give the setting some thought. A run lists the last 200 cells each program ran,
keeps failed ones longest and counts the rest.

A production write asks for a confirmation when the program gets to it, with
the exact request or SQL, and the program waits up to ten minutes. *Allow all* also
allows what the same cell writes later in that run, unseen, except a first
UPDATE or DELETE without WHERE. Answering no
stops the program; what it sent before stays. **Run without asking** lists the
cells that write to production or may empty a table; once turned on, every
later run of the notebook goes without these questions, also in the background,
until you turn it off. It holds for you in that browser, also after your own
saves there; when someone else saves the notebook you are asked again. Agents
and endpoints cannot use it.
In a schedule only the target's
own permission for schedules allows such a write. **Preview writes** runs the
program up to its first write or email and shows that one. The run history
groups the cells a program ran under it; click the program to see them.

Path, headers and body of a sink are templates with `.data`, `.cells`, `.user`
(the username the run uses) and `.rows`, with the same functions as SQL
templates. Printed values are escaped for their place: URL-encoded in the path
and written as JSON in the body (a path value holding `/`, `\`, `%` or `;` is
refused), so `{{ .data.dry_run }}` stands without
quotes. Loops are not available; `{{ .rows | json }}` writes the list.

- **Batch** is the most rows of one request, up to 10,000. With a batch of 1
  the row is `.row`, also in the path.
- **Keep together by column** never splits rows with the same value over two
  requests, so the API can keep a group in one transaction. A group larger
  than the batch is an error.
- **Send as null** lists texts sent as JSON `null`, such as `["", "null"]`.
- **Keep of the answer** lists fields of the API's JSON answer, such as
  `payload.nodes, payload.errors`. The result then holds only these, nested as
  in the answer, and fields that are missing are left out. Without it the
  first 64 KiB of an answer are kept, so a longer one cannot be read with
  `json.decode`. An answer may have the size of the notebook's result budget;
  a longer one, or one that is not JSON, is kept as its first 64 KiB. A refused
  request always keeps the API's own message.
- The first refused request stops the cell and shows the API's own answer,
  unless *Continue after a refused request* is on; the cell fails either way.

All rows are read, and every request is rendered and checked, before the first
one is sent. Rows are held in memory, up to the server's row limit and 64 MiB
of requests; rows taken from another cell also count towards the notebook's
result budget; a query that returns more is refused rather than sent in part.
Requests are not one transaction: those accepted stay when a later one fails.
Nothing is sent again automatically. When a request gets no answer, the API may
still have taken it, so prefer APIs whose writes can be repeated.

**Preview writes** shows the number of requests and the first three. A
production API asks for a confirmation of exactly these requests. The result
lists status, rows, time and answer per request; the run history keeps status,
rows and time only.

#### Example: load a hierarchy

`bulk-import` takes `{"dry_run": bool, "nodes": [...]}`. The source database is
too old to build JSON itself, which dataport does here.

| Cell | Type | Settings |
| --- | --- | --- |
| `nodes` | SQL, source database | `SELECT client, level, node, parent, valid_from, valid_to FROM …` |
| `push_nodes` | Send to HTTP API | rows of `nodes`; `POST /v1/hierarchies/{{ .data.namespace }}/bulk-import`; batch 5000; keep together by `client`; null `["", "null"]` |

Body, with the parameters `namespace` and `dry_run` (default `true`):

```
{"dry_run": {{ .data.dry_run }}, "nodes": {{ .rows | json }}}
```

Run it with `dry_run` true and read the answers, then with
`{"dry_run": false}`. Running it once more should report every node as
unchanged.

#### Example: remove what the source no longer has

If the API can do this itself, such as with a `terminate_missing` option of
`bulk-import`, set that in the body and stop here. Otherwise add per-row
requests:

| Cell | Type | Settings |
| --- | --- | --- |
| `service` | Read from HTTP API | `/v1/hierarchies/{{ .data.namespace }}/merchant`, list `nodes`, with the paging and total of the API |
| `extra` | Compare | rows of `service` missing in `nodes`, keys `level, node` |
| `guard` | Check | rows of `extra`, at most 100 |
| `terminate` | Send to HTTP API | rows of `guard`; batch 1; `POST /v1/hierarchies/{{ .data.namespace }}/{{ .row.level }}/{{ .row.node }}/terminate` |

This path has no dry run, so use **Preview writes** first. A comparison refuses
a cell whose rows were cut by a row limit, and an empty second cell unless
allowed, since either would remove nodes that still exist.

### Import/export and Saz compatibility

**Export notebook** downloads its definition as JSON, without credentials,
results, sharing grants or tokens. **Import JSON / Saz** creates a new,
unpublished local draft from a dataport document or a Saz note JSON object
(`name`, `path`, `content.cells`); the Saz API's `data` wrapper is accepted
too. Source/target database names are matched to
dataport connections where possible; review every connection before saving.

Cell order, paths, descriptions, enabled/output/template flags,
dependencies, limits and compatible transfer configuration are carried over.
Saz source-scan conversions (`map_type.column`) become the mapping's **Read
as** type, combined with its destination conversion in one mapping; Saz's
skip-error without a message becomes **on any row error**. Unknown types and
encodings are refused, never silently substituted. Saz templates printed values straight
into the SQL text (`'{{ .data.status }}'`); dataport refuses that, so rewrite
each value as a bound parameter without quotes, for example
`{{ .data.status | param }}`. The supported mugo functions keep working inside
that pipeline; the server-reaching ones listed above do not. Inputs used
through `.data` must be declared in Parameters. Imported notebooks do not
inherit the old shared-token model.

The new UI labels are translated in English and Turkish; the other existing
locales currently use English for the notebook namespace.

## Single sign-on

Admins add OpenID Connect / OAuth2 providers under Settings → Single
sign-on (Keycloak, Entra ID, Google, Okta, Dex…). By default only existing
users can sign in: an identity is linked to the user with the same verified
email, or an admin-created link. Optionally users are created on first
sign-in, restricted to email domains, and the admin role and groups are
synced from a claim such as `realm_access.roles` on every sign-in.

## Supported databases

New connections start with a database picker (search, categories, tiles or
list), after DBX's. Each database then asks only for what it needs: host and
port, a file, or an ODBC connection string.

| Database | Read-only enforcement | Grid editing | Build |
| --- | --- | --- | --- |
| PostgreSQL (and CockroachDB, YugabyteDB, Timescale…) | read-only transaction | yes | both |
| MySQL / MariaDB (and TiDB, PlanetScale…) | read-only transaction + statement checks | yes | both |
| SQL Server / Azure SQL | statement checks, always rolled back | yes | both |
| Oracle (go-ora, no Instant Client) | `SET TRANSACTION READ ONLY`, no database links | yes | both |
| ClickHouse | server setting `readonly=2` | no (no transactions) | both |
| Trino / Presto | read-only transaction; writes run in autocommit | no | both |
| Qdrant, Milvus / Zilliz, Chroma, Pinecone (vector databases, REST API) | read-only grants refuse writes before they are sent | no (own workspace) | both |
| MongoDB (and Atlas, FerretDB, DocumentDB, Cosmos DB for MongoDB) | read-only grants refuse writes, and pipelines with `$out` or `$merge`, before they are sent | no (own workspace) | both |
| DynamoDB (and DynamoDB Local) | read-only grants refuse writes and PartiQL statements other than SELECT | no (own workspace) | both |
| Redis, Valkey (and ElastiCache, Upstash, Dragonfly…) | read-only grants refuse writes and commands the server marks as writing; session and admin commands are always refused | no (own workspace) | both |
| Elasticsearch, OpenSearch (vector search on indices) | read-only grants refuse writes before they are sent | no (own workspace) | both |
| Cassandra, ScyllaDB (and Amazon Keyspaces, Astra) in CQL | statement checks only (no transactions); `USE` is refused | no | both |
| Databricks (SQL warehouse or cluster) | statement checks only (no transactions); give the token only the grants it needs | no | both |
| SQLite (file) | `PRAGMA query_only`, `mode=ro` for read-only connections; no `ATTACH` | yes | both |
| DuckDB (file) | `access_mode=read_only`; external access off and configuration locked | yes | `dataport-cgo` |
| ODBC (Ingres, DB2, Informix, Teradata, HANA…) | statement checks, always rolled back | yes | `dataport-cgo` |

The container image runs the cgo build, so every database above works in
it. Its base image (`ghcr.io/rakunlabs/dock/db/multi`) brings unixODBC and the
ODBC drivers, registered in `/etc/odbcinst.ini` as `DB2`,
`ODBC Driver 18 for SQL Server`, `PostgreSQL Unicode` and `MariaDB Unicode`
(use them as `Driver={DB2};…`). Ingres is not included, as Actian's license
does not allow redistribution; to add it, build your own image on top of
dataport's as described in
[dock/images/db](https://github.com/rakunlabs/dock/tree/main/images/db#adding-ingres). Mount SQLite and DuckDB files under `/files`. Releases also
ship binaries, as dbq does: `dataport` is pure Go and runs anywhere without
ODBC and DuckDB; `dataport-cgo` (linux/amd64) has them. It is built in
AlmaLinux 8, so it runs on glibc 2.28 and newer (RHEL 8, Debian 10, Ubuntu
18.10 and later), and its archive ships unixODBC in `lib/` next to the binary,
so nothing has to be installed: keep `lib/` beside `dataport-cgo`. The ODBC
drivers themselves still come from the host (`/etc/odbcinst.ini`, or
`ODBCSYSINI` pointing to another directory). `make build-cgo` builds it
locally in the same container (needs docker) and
`make build-container` builds the image. Drivers missing from a build show in
the picker as unavailable.

- **Oracle**: the database field is the service name; set the SID option to
  connect by SID instead. Scripts may hold PL/SQL blocks; end each with a
  line holding only `/`, as in SQL*Plus.
- **Trino**: the database field is the catalog. A username is required;
  a password needs TLS.
- **Databricks**: the host is the workspace host name and *HTTP path* comes
  from the warehouse's *Connection details*. The database field is the
  catalog (optional; the workspace default otherwise). Sign in with a
  personal access token, or choose *Service principal (OAuth)* and give the
  client id and secret. Schemas, tables and columns come from Unity Catalog's
  `information_schema`; the legacy `hive_metastore` catalog is read with
  `SHOW SCHEMAS`, `SHOW TABLES` and `DESCRIBE TABLE`. Statements run one by one
  without a transaction, so a read-only grant is only as strict as the
  statement checks: use a token whose own grants match the connection.
- **MongoDB** is a document database: it opens in a workspace of its own
  instead of the SQL editor. The tree lists its collections as
  `database.collection` (only the collection when the connection names a
  database; without one, every database the account may read is listed). A
  collection tab finds documents with a filter, a projection and a sort, a
  page at a time, counts them, and runs aggregation pipelines; it shows the
  estimated count, the indexes and the top-level fields of a sample of 100
  documents with their types. Documents, filters and updates are Extended JSON
  as mongosh writes it (`{"$oid": "…"}`, `{"$date": "…"}`), so an edited
  document keeps its types. Writable connections insert documents, edit one
  (replaced whole by its `_id`), update the documents a filter matches with
  update operators or a pipeline, and delete selected or matching documents;
  production asks first. Updating or deleting many documents needs a filter:
  to touch them all, write `{"_id": {"$exists": true}}`. A pipeline with
  `$out` or `$merge` writes, and is refused on read-only grants. The host is a
  host name, a list of them (`a,b:27018`), or a `mongodb://` or
  `mongodb+srv://` string without the account; "mongodb+srv://" in the form
  does the same for a plain host. The account signs in against `admin`
  unless the extra parameters name another `authSource`. The extra
  parameters take one `name=value` a line from the options that tune the
  connection (`replicaSet`, `readPreference`, `w`, timeouts, pool sizes,
  `compressors`…); authentication mechanisms and TLS files are refused, as
  they could sign in with the dataport server's own identity or read its
  files. 64-bit integers and whole doubles keep their `$numberLong` and
  `$numberDouble` forms, so an edited document keeps its number types. A
  pipeline with `$out` replaces a collection and counts as a schema change:
  it asks as one, and agents need DDL access for it. Through a proxy, SRV and
  host names are looked up by dataport. Clients are kept per connection and
  closed after 10 minutes unused.
- **DynamoDB** opens in the document workspace: tables are collections and
  items documents. Items are plain JSON with the types JSON lacks tagged as
  MongoDB does: sets as `{"$SS": […]}`, `{"$NS": […]}` or `{"$BS": […]}`,
  binary as `{"$B": "base64"}`; numbers keep every digit. Filters are PartiQL
  conditions (`status = 'open' AND total > 10`) or an object of attributes to
  match; DynamoDB does not sort. A tab also runs PartiQL statements a page at
  a time: SELECT reads, INSERT, UPDATE and DELETE write. Items are inserted
  (never over an existing key), replaced whole and deleted by their primary
  key; changes by condition go through PartiQL. The table's estimated item
  count, primary key and secondary indexes show above the items; a count
  with a condition reads the matching items. The database field is the
  region; the host is empty for AWS, or an endpoint such as
  `http://localhost:8000` for DynamoDB Local. Sign in with an access key id
  and its secret: dataport never uses its own AWS credentials for a
  connection.
- **Redis and Valkey** are key-value databases: the tree lists the numbered
  databases holding keys (the connection's own first, from its database
  number, 0 when empty), and each opens a tab. Keys are listed with `SCAN`
  by a glob pattern and a type, a page at a time, so a large keyspace never
  blocks the server; each shows its type and time to live. A key's value is
  shown by its type: a string (base64 when not UTF-8), a hash's fields, a
  list's or set's members, a sorted set's members with scores, a stream's
  latest entries; values are cut at 1000 elements or 1 MB. Writable
  connections add keys, replace a whole string, hash, list, set or sorted set
  value (in one transaction, keeping its expiry), change the expiry and
  delete keys. The command console runs commands as redis-cli takes them
  (`\xHH` escapes included), from a list of those that read or change the
  keys of the open database; writes follow the read-only and production
  rules. Everything else is refused: commands that change the session or
  reach past one database or server (`SELECT`, `MULTI`, `CLIENT`, `MOVE`,
  `COPY … DB`, `MIGRATE`, `FLUSHALL`…), block (`BLPOP`, `XREAD BLOCK`),
  subscribe, administer the server (`CONFIG`, `ACL`, `MEMORY PURGE`…), and
  scripts (`EVAL`, `EVAL_RO`, `FCALL`…), which could do any of these. Keys and
  stream fields that are not UTF-8 show as `base64:…` and are found by that
  name.
  Username is an ACL user, or empty for a password alone. A cluster is reached
  through a single endpoint, as cloud services give it; sentinel is not
  supported.
- **Cassandra and ScyllaDB** run CQL in the SQL editor: keyspaces are the
  schemas (the connection's keyspace first), tables and materialized views
  the objects, and the partition key, then the clustering columns, come
  first among a table's columns. Collections, tuples and user types show as
  JSON, blobs as `0x…`. CQL has no transactions: every statement takes effect
  on its own, a read-only run is held to SELECT and DESCRIBE by the statement
  checks, and rows cannot be edited in the grid. `USE` is refused, as
  sessions are pooled; write `keyspace.table`. A table view pages by reading
  the rows before the page too (CQL has no OFFSET), and a filter adds `ALLOW
  FILTERING`; result counts are not available. The host takes one contact
  point or several, comma-separated; "Local data center" prefers one DC and
  "Consistency" sets the level (LOCAL_QUORUM by default). Through a proxy
  only the contact points are used.
- **Qdrant** is a vector database: it opens in a workspace of its own instead
  of the SQL editor. The tree lists its collections; a collection tab browses
  points with a Qdrant JSON filter (`{"must": [...]}`), counts them, and runs
  similarity searches by vector or by a stored point's id, with a named vector
  and a score threshold. Writable connections add or replace points (JSON) and
  delete selected points or every point a filter matches; production asks
  first. Every scroll, search and write goes to the query log as a short
  description. The password is the API key; a host written as `https://…`
  turns TLS on. A request takes at most 1000 points and 4 MB.
- **Milvus** (2.4 and later, and Zilliz Cloud) opens the same way, over its
  RESTful API v2 on port 19530. The database field is the Milvus database
  (empty for `default`); sign in with a username and password, or put a
  Zilliz API key in the password alone. Filters are Milvus expressions, such
  as `lang == "en" and year > 2020`. The primary key is a point's id, vector
  fields its vector, every other field (dynamic ones too) its payload. A
  listing pages through at most 16384 points; a collection must be loaded to
  be searched, and reads follow its consistency level.
- **Elasticsearch and OpenSearch** show their indices as collections, the
  documents as points: `_id`, the `dense_vector` (Elasticsearch 8) or
  `knn_vector` (OpenSearch) fields as vectors, the rest of `_source` as the
  payload, and the mapped fields as the indexed ones. Filters are query DSL
  objects, such as `{"term": {"lang": "en"}}`; the score threshold is
  `min_score`. A username signs in with basic authentication; a password
  alone is an API key. Indices without vector fields can be browsed too.
  Listings page through at most 10000 documents (`index.max_result_window`).
- **Chroma** (1.x and Chroma Cloud, API v2, port 8000): the database field is
  `tenant/database`, or a database of the default tenant; empty is
  `default_tenant/default_database`. A password alone is a token
  (`x-chroma-token`); with a username, basic authentication. A record's
  metadata is the payload and its document the payload's `document`. Filters
  are where clauses on the metadata, such as `{"lang": "en"}`. Scores are
  distances: smaller is nearer, and the threshold is a maximum distance.
- **Pinecone** needs no host: indexes are read from api.pinecone.io (or the
  host given, such as Pinecone Local) and each is reached at its own host.
  The password is the API key. An index is a collection, and each namespace
  besides the default one a collection `index/namespace`. Filters are
  metadata filters, such as `{"lang": {"$eq": "en"}}`. Listing points needs a
  serverless index and takes no filter, nor does counting; searches do.
- **SQLite and DuckDB** open files on the dataport server, only inside
  `DATAPORT_QUERY_FILE_DIR`. Paths outside it, symlinks leading out of it and
  the data directory are refused; the file must exist.
- **ODBC** takes a connection string (`DSN=…` from `odbc.ini`, or
  `Driver=…;Server=…`). The username and password are added as `UID` and
  `PWD`, so users may sign in with their own account. The catalog dialect
  (`ingres`, `db2`, `mysql`, `mssql`, `postgres`, or `information_schema`)
  selects how schemas, tables and columns are read.

## MCP

AI agents (Claude Code, Cursor, VS Code…) can use dataport through the Model
Context Protocol (streamable HTTP). Settings → *MCP access* shows the
address and the client setup.

`dataport_explain` returns the plan of one statement with its estimated
costs; with `analyze` the statement runs and is rolled back, which counts as
a write for the agent's access when the statement writes.

### Agent access

Each user decides under **Settings → MCP access → Agent access** which of
their connections agents may use: drag a connection between *Available to
agents* and *Hidden from agents*, and choose per connection whether agents
may **read**, **write** (change data) or also change the **schema** (DDL).
Connections shared later start hidden or read-only, as the user chooses.
The choice is one per user, read on every call, and applies at once to all
of the user's tokens and signed-in clients. The user's own grant, read-only
tokens and production confirmation remain upper limits. Until a user saves a
choice, agents may only **read**, on every connection the user can reach.

**Endpoints**

- `<base path>/mcp` serves every connection shared with the user; tools take
  a connection name.
- `<base path>/mcp/<connection>` serves one connection, such as
  `/mcp/orders-db`. The agent sees nothing else and needs no connection
  name, so one client can hold a server per database.

**Signing in**

- *Browser sign-in (OAuth)*: add the server without a token,
  `claude mcp add --transport http dataport https://dataport.example.com/mcp`.
  The first time, the client opens dataport in the browser; the user signs
  in (password or SSO) and approves. Which databases the client may use,
  and what it may do on each, follow *Agent access* above, so the sign-in
  asks for neither; a client added with the address of one connection
  (`/mcp/<name>`) shows that connection and uses only it. *Remember this client* approves it again later without
  asking, until its access is revoked. The client renews its access by itself. dataport is the
  OAuth 2.1 server: dynamic client registration, PKCE (S256), one-hour
  access tokens and rotating refresh tokens that live as long as the
  longest token lifetime in *Settings → Server limits*.
- *Access tokens*: for clients without browser sign-in, scripts and CI,
  create a `dpt_…` token (optionally for one connection) and send it as a
  bearer token:

```sh
claude mcp add --transport http dataport https://dataport.example.com/mcp \
  --header "Authorization: Bearer dpt_…"
```

Both kinds show under *Your tokens* and can be revoked there. Behind a
reverse proxy set the external URL under *Settings → Sessions → External
URL* (or `DATAPORT_AUTH_EXTERNAL_URL`, which the saved value overrides), so
the OAuth and SSO addresses dataport announces are the public ones. Give it
with any path the proxy serves dataport under, such as
`https://example.com/tools`; the base path is added after it. It applies at
once, on every replica within a minute. Without it, dataport builds them
from `X-Forwarded-Proto`, `X-Forwarded-Host` and, for a proxy that serves
dataport under a path it strips, `X-Forwarded-Prefix`; a proxy that strips
a path and sends no prefix makes clients register at an address that does
not exist, which Claude Code reports as "dynamic client registration
rejected (HTTP 404)". Clients that find no metadata may also register at
`/register`, `/token` and `/authorize`, which dataport answers.

A signed-out user who starts a sign-in is sent to the sign-in page (also
through SSO) and then back to the approval. A client the user chose to
remember is approved at once after signing in. Admins see every registered
client under *Settings → MCP clients*, with its redirect URI, tokens and
last use, and can remove one, which revokes its tokens and approvals.
Registrations never approved are removed after a day.

An agent acts as its user and gets nothing more:

- only the connections granted to the user (and, for a token or endpoint
  of one connection, only that one), with the same read-only and
  own-account rules; host and credentials are never shown;
- a token can be read-only, which hides the write tool and keeps every run
  read-only even where the user may write;
- writes on production connections ask the user to confirm the exact SQL
  through the client (MCP elicitation); clients that cannot ask are refused;
- every statement goes to the query log with source `mcp`, filterable under
  Settings → Query log;
- revoking a token or disabling the user stops it at once.

Tools: `dataport_list_connections`, `dataport_list_schemas`,
`dataport_list_tables`, `dataport_describe_table`, `dataport_schema_context`
(one line per table, cheap on tokens), `dataport_table_docs` (everything
code needs about given tables: columns with comments and defaults, ready
`JOIN` clauses both ways, unique keys for upserts, triggers, a view's
definition, row estimates and the columns of related tables),
`dataport_schema_report` (the documentation's map and anomalies of a whole
schema), `dataport_query` (read-only, rolled back), `dataport_export` and
`dataport_execute` (only for tokens that may write).

**Pages and errors.** `dataport_query` and `dataport_run_notebook` return at
most *rows per statement* rows per statement and say so as `row_limit`; a
`max_rows` above it is lowered to it. A cut result has `truncated` and a
`next_cursor`: the same call with `cursor` returns the rows after it, by
running the statement (or the notebook cell with its dependencies) again and
skipping the rows already returned, so paged SQL needs an `ORDER BY`. A
cursor is sealed with the secret key, works on every replica of the same
dataport for six hours and only with the same user, connection or notebook
cell and SQL or inputs; notebook cells page only when the plan writes
nothing. `max_bytes` ends a page before its rows pass a size, and
`max_cell_chars` changes where long values are cut (`-1` keeps them whole).
A failed statement or notebook run is a tool error (`isError`), whose second
text block is `{"error": …, "result": …}`. Answers name the dataport
`instance` that gave them, so a client with several dataport servers can tell
them apart. Notebooks an agent creates start shared with everyone, as
those made in the workspace do; with `private: true` one starts shared with
nobody, which is refused unless an administrator allows private notebooks.

**Exports to files.** The reading tools return a capped page into the
conversation. When the user wants the data itself, `dataport_export` writes
all of it to a file on the user's machine, as CSV, JSON or NDJSON (one object
a line):

- SQL connections: every row of one reading statement, or whole tables, also
  as SQL `INSERT` statements with the `CREATE TABLE` statements if asked.
  Several tables in CSV, JSON or NDJSON come as a zip with a file each;
- document connections: every document of a collection a filter matches,
  with a projection and sort as for `dataport_document_find`, or the result of
  a MongoDB pipeline (`$out` and `$merge` are refused), or of a DynamoDB
  PartiQL `SELECT`. In CSV the columns are those of the projection, else the
  fields of the first document; values such as `{"$oid": …}` are written as
  their value and nested ones as JSON;
- key-value connections: every key a pattern (and a type) matches, each with
  its type, time to live and whole value, up to a million elements or 64 MiB
  of a string per key; a longer value is cut and marked `truncated`.

The tool checks the export (the statement is one read, the tables exist, the
database accepts the account) and returns a link with a command such as:

```sh
curl -sS --fail-with-body --compressed -o 'orders.csv.part' 'https://dataport.example.com/mcp/export/…' && mv 'orders.csv.part' 'orders.csv'
```

The agent runs it on the user's machine; the file gets its name only once it
is complete, and when the download fails the reason is in the `.part` file.
An agent that cannot run commands gives the user the link to open in the
browser. Link previews that send `HEAD` do not use the link up. The rows stream from the
database into the download, gzip-compressed on the way, and are never stored
on the server. The link needs no token but:

- opens **once**, on any replica, and expires after 10 minutes; only a hash of
  it is stored, so a link seen later, such as in a proxy log, is useless.
  A link opened on another dataport (another store) answers 404 "this
  dataport instance did not make this download link" rather than 410;
- is checked again when it opens: the user, the token (revoked or expired),
  the grant, the connection's visibility to agents and the user's MCP access;
- runs the read in a read-only transaction on SQL databases, like
  `dataport_query`;
- is written to the query log with source `mcp` and the number of rows.

**Reading an export through MCP.** An agent that cannot reach the link's
address, such as one in a sandbox that resolves only the MCP server, exports
with `delivery: "mcp"`. The export then runs in the background into the
store, in chunks of 256 KiB, up to 512 MiB, and `dataport_export` returns an
`export_id`. The agent reads the file with `dataport_export_read`
(`export_id`, `offset`, `length` up to 1 MiB, optionally `gzip`), base64
encoded, from `next_offset` until `eof`; while `status` is `running` the
file is still being written. Any replica answers; the file is kept for an
hour, only for its user, and the grant is checked again on every read. A
failed export answers the reason on the next read, and one cut off by a
crash of its server says so within about two minutes.

Links are built on the external URL when one is set, otherwise on the address
the agent reached dataport at. Under *Settings → Server* administrators can
turn exports for agents off, cap the rows of one export and give exports a
time limit of their own instead of the connection's (the server's maximum
still applies).

Vector connections (`kind: vector` in `dataport_list_connections`: Qdrant,
Milvus, Elasticsearch, OpenSearch, Chroma and Pinecone) have tools
of their own: `dataport_vector_collections`, `dataport_vector_describe_collection`
(vectors with size and distance, point count, indexed payload fields),
`dataport_vector_scroll` (points with a payload filter, a page at a time) and
`dataport_vector_search` (nearest points to a vector or a stored point). Tokens
that may write also get `dataport_vector_upsert` and `dataport_vector_delete`,
which need *write* agent access on the connection and the user's confirmation
on production connections. The SQL tools refuse vector connections and point
to these. dataport does not compute embeddings: the agent passes the vector.

Document connections (`kind: document`: MongoDB, DynamoDB) have
`dataport_document_collections`, `dataport_document_describe_collection`
(estimated count, indexes, sampled fields with their types),
`dataport_document_find` (filter, projection, sort, a page at a time),
`dataport_document_count` and `dataport_document_aggregate`. Tokens that may
write also get `dataport_document_insert`, `dataport_document_update` and
`dataport_document_delete`; these, and pipelines with `$out` or `$merge`, need
*write* agent access and the user's confirmation on production connections.
On DynamoDB, `dataport_document_statement` runs PartiQL; statements other
than SELECT follow the same rules as writes.

Key-value connections (`kind: keyvalue`: Redis, Valkey) have
`dataport_kv_databases`, `dataport_kv_scan` (keys by pattern and type, with
their times to live), `dataport_kv_get` (a value by its type) and
`dataport_kv_command` (one command; writes need a token that may write).
Tokens that may write also get `dataport_kv_set`, `dataport_kv_expire` and
`dataport_kv_delete`, under the same agent access and confirmation.

**Search index push over MCP.** Administrators, with a token not tied to one
connection, also get tools to keep up what the push to a search index tells
agents about the databases, so an agent that reads the code using a schema
can write it down:

- `dataport_docs_export_settings`: the collection, its description, every
  pushed connection with its schemas and notes, and the last push;
- `dataport_docs_export_set_description`: the collection description (empty
  restores the default);
- `dataport_docs_export_set_note`: the note of one schema of a pushed
  connection, or of all its schemas; empty removes it. Connections are added
  to the push in the admin UI;
- `dataport_docs_lookup_tables`, `dataport_docs_set_lookup_tables`: the
  tables of a connection whose rows the documentation shows; setting
  replaces the whole list and rebuilds the connection's documentation;
- `dataport_docs_export_push`: push now, in the background.

Changes are checked like the admin UI's and logged with the user and token.
Read-only tokens get only the settings. Table and column descriptions belong
in the database's own comments (`COMMENT ON`), which the documentation
already carries; `dataport_execute` writes them where the token may change
the schema.

**Notebooks over MCP.** An agent can manage the user's notebooks with the
same rules as the workspace:

- `dataport_list_notebooks`, `dataport_get_notebook`: the notebooks the user
  owns or that are shared with them, and a notebook's cells (connection
  names, SQL, flags, dependencies, transfer and HTTP settings), parameters and version;
- `dataport_notebook_guide`: how to choose cells and write programs, with an
  example and what this server allows; agents read it before writing notebooks
  with HTTP cells or programs. `dataport_list_connections` tells the requests
  each HTTP API allows;
- `dataport_run_notebook`: run the saved draft, or with `published` the
  published snapshot, or one `cell` with its dependencies, with `inputs` for
  its parameters; `preview` renders write cells without running them, and
  `background` returns a run id at once;
- `dataport_notebook_runs`, `dataport_cancel_notebook_run`: follow and stop
  the caller's runs, of one notebook or all (administrators see every run). One
  run tells the errors of its cells, unless it uses a connection closed to agents;
- `dataport_list_notebook_schedules`, `dataport_save_notebook_schedule`,
  `dataport_run_notebook_schedule`, `dataport_delete_notebook_schedule`: the
  user's own schedules; administrators may list everyone's. The user confirms
  a schedule that is turned on, may empty tables, or writes when run now; a client that cannot ask may save it
  turned off. Its cells must fit the agent's own access. Schedules of service
  users are changed in dataport only;
- `dataport_notebook_schedule_mail`: show the email of a schedule for a made-up
  run, or send it as a test once the user confirms;
- `dataport_save_notebook`: create a notebook, or replace a draft the user may
  edit; updates need the current `version`, so a concurrent change is never
  overwritten, and cells name connections the user was granted;
- `dataport_notebook_state`: show what programs remember between runs, or
  replace it once the user confirms;
- `dataport_publish_notebook`, `dataport_share_notebook`,
  `dataport_delete_notebook`: owner (or administrator) only. Shares name users
  and groups; the list is replaced as a whole.

Schedules run without asking anyone. When an agent saves the draft or
publishes the version that a turned-on schedule runs, and it has cells that
write, or publishes one that writes where endpoints may do so unasked, the user confirms the change first; clients that cannot ask are refused.

Read-only tokens get only the reading and running tools, and their runs
refuse write and transfer cells. A token or endpoint for one connection only
sees notebooks whose cells (draft and published) all stay on that connection.
Writes on production connections are shown to the user through the client
(MCP elicitation): dataport previews the run, asks with every rendered
statement and its bound values, and runs only those exact statements;
dependency values that change in between are refused rather than run.
Clients that cannot ask are refused, though they may still preview. Notebook
statements go to the query log with source `mcp`; run history records the
source too.

Integration tests run against `make env`: `go test -tags integration ./internal/engine/`.
