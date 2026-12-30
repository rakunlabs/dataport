import { api, qs } from './client';
import type { ExecResult } from './types';

export interface NotebookCell {
  transfer?: NotebookTransfer;
  sink?: NotebookSink;
  request?: NotebookRequest;
  compare?: NotebookCompare;
  check?: NotebookCheck;
  program?: NotebookProgram;
  // Left out when the whole notebook runs: for trying out, for cells that
  // need it and for programs that call it.
  manual?: boolean;
  id: string;
  path: string;
  description: string;
  connection_id: string;
  sql: string;
  enabled: boolean;
  output: boolean;
  collapsed: boolean;
  template: boolean;
  write: boolean;
  max_rows: number;
  timeout_sec?: number;
  dependencies: string[];
}
export interface NotebookMapping { source: string; target: string; source_type?: string; type: string; nullable: boolean; template: string; encoding: string }
export interface NotebookTransfer {
  connection_id: string; schema: string; table: string; wipe: boolean; batch: number; mappings: NotebookMapping[]; keep_unmapped?: boolean;
  // A row whose insert error contains one of these texts is skipped, or
  // any row with skip_all; past max_skipped the transfer stops.
  skip_error: string; skip_errors?: string[]; skip_all?: boolean; max_skipped?: number;
  // given: the rows come from the program that calls the cell.
  given?: boolean;
}
// A sink sends rows to an HTTP API connection as JSON; path, headers and
// body are templates.
export interface NotebookSink {
  connection_id: string; from?: string; method: string; path: string; headers?: Record<string, string>; body: string;
  batch: number; group_by?: string; null_values?: string[]; continue_on_error?: boolean;
  // given: the rows come from the program that calls the cell.
  given?: boolean; format?: 'csv'; columns?: string[];
  // answer: dotted paths kept of the API's JSON answer.
  answer?: string[];
}
// A request reads rows from an HTTP API; rows is the path of the list.
export interface NotebookRequest { path: string; headers?: Record<string, string>; rows?: string; paging?: NotebookPaging; total?: string; format?: 'csv' }
export interface NotebookPaging { type: 'next' | 'link' | 'cursor' | 'page' | 'offset'; path?: string; param?: string; start: number }
// A check stops the run unless a cell has an allowed number of rows, and
// passes those rows on.
export interface NotebookCheck { from: string; min?: number; max?: number; message?: string }
export type NotebookCellType = 'sql' | 'transfer' | 'sink' | 'request' | 'compare' | 'check' | 'program';
// A Starlark program; calls are the cells ctx.run may run.
export interface NotebookProgram { code: string; calls?: string[]; email?: boolean }
// A write a running program waits to have confirmed.
export interface NotebookQuestion { run: string; key: string; cell: string; connection: string; sql: string; args?: unknown[] }
// A compare returns the rows of left that right lacks, by keys.
export interface NotebookCompare { left: string; right: string; keys: string[]; allow_empty?: boolean }
export interface NotebookHTTPSummary { requests: number; failed: number; rows: number; batches?: { status: number; rows: number; duration_ms: number }[] }
export interface NotebookParameter { name: string; type: 'string' | 'number' | 'boolean' | 'json'; required: boolean; default?: unknown }
export interface NotebookDocument { cells: NotebookCell[]; parameters: NotebookParameter[] }
export interface Notebook {
  id: string;
  owner_id: string;
  name: string;
  path: string;
  document: NotebookDocument;
  version: number;
  published_version: number;
  permission: 'owner' | 'edit' | 'run' | 'view';
  // Set in listings: the owner's username.
  owner_name?: string;
  created_at: number;
  updated_at: number;
}
export interface NotebookCellResult {
  path: string;
  status: string;
  error?: string;
  duration_ms: number;
  result?: ExecResult;
  sql?: string;
  args?: unknown[];
  confirmation?: string;
  // The cell runs only with its confirmation: a production write, or an
  // UPDATE or DELETE without WHERE.
  needs_confirmation?: boolean;
  // The connection the cell ran on, when it started and the rows it read
  // or changed; kept in the run history.
  connection?: string;
  started_at?: number;
  rows?: number;
  http?: NotebookHTTPSummary;
  // The program that ran the cell.
  called_by?: string;
  // Parts a program read the cell in, and earlier cells a program ran that
  // are no longer listed.
  batches?: number;
  omitted?: number;
}
export interface NotebookResult { id: string; status: string; error?: string; cells: NotebookCellResult[]; duration_ms: number }
export interface NotebookRun {
  id: string;
  status: string;
  version: number;
  source: string;
  created_at: number;
  updated_at: number;
  info: { cells?: NotebookCellResult[]; error?: string; duration_ms?: number };
  user_id: string;
  notebook_id: string;
  cancel_requested?: boolean;
  // Who ran it and which notebook.
  username?: string;
  notebook_name?: string;
  notebook_path?: string;
}
export interface NotebookRunFilter { notebook?: string; status?: string; source?: string; q?: string; user?: string; from?: number; to?: number; mine?: boolean; limit?: number; offset?: number }
export interface NotebookAccess { subject_type: string; subject_id: string; permission: string }
export interface NotebookSubject { id: string; name: string; type: string }
export interface NotebookContent { name: string; path: string; document: NotebookDocument }
export interface NotebookRunRequest { version: number; cell: string; background: boolean; data: Record<string, unknown>; preview: boolean; confirmations: Record<string, string>; allow_writes?: boolean }

export const listNotebooks = () => api.get<Notebook[]>('/notebooks');
export const getNotebook = (id: string) => api.get<Notebook>(`/notebooks/${id}`);
export const createNotebook = (body: NotebookContent) => api.post<Notebook>('/notebooks', body);
export const updateNotebook = (id: string, body: NotebookContent & { version: number }) => api.put<Notebook>(`/notebooks/${id}`, body);
export const deleteNotebook = (id: string) => api.del(`/notebooks/${id}`);
export const publishNotebook = (id: string, version: number, publish: boolean) => api.post<Notebook>(`/notebooks/${id}/publish`, { version, publish });
export const runNotebook = (id: string, body: NotebookRunRequest, signal?: AbortSignal) => api.post<NotebookResult | NotebookRun>(`/notebooks/${id}/run`, body, signal);
export const getNotebookQuestion = (id: string) => api.get<NotebookQuestion | null>(`/notebooks/${id}/question`);
export const answerNotebookQuestion = (id: string, q: NotebookQuestion, allow: boolean, all = false) => api.post(`/notebooks/${id}/runs/${q.run}/answer`, { key: q.key, allow, all });
export const listNotebookRuns = (id: string, offset: number, limit = 25) => api.get<NotebookRun[]>(`/notebooks/${id}/runs${qs({ limit, offset })}`);
export const listAllNotebookRuns = (f: NotebookRunFilter) =>
  api.get<{ items: NotebookRun[]; more: boolean }>(`/notebook-runs${qs({ ...f, mine: f.mine ? '1' : undefined })}`);
// Errors and what programs printed are only given for one run, to who ran it
// and administrators.
export interface NotebookRunDetails { status: string; errors?: { cell: string; error: string }[]; output?: { cell: string; at: number; text: string }[] }
export const getNotebookRunDetails = (id: string, runId: string) => api.get<NotebookRunDetails>(`/notebooks/${id}/runs/${runId}`);
// What the programs of a notebook remember between runs.
export interface NotebookState { values: Record<string, unknown>; version: number; updated_at: number }
export const getNotebookState = (id: string) => api.get<NotebookState>(`/notebooks/${id}/state`);
export const setNotebookState = (id: string, values: Record<string, unknown>, version: number) => api.put<NotebookState>(`/notebooks/${id}/state`, { values, version });
export const cancelNotebookRun = (id: string, runId: string) => api.post(`/notebooks/${id}/runs/${runId}/cancel`);
export const getNotebookAccess = (id: string) => api.get<NotebookAccess[]>(`/notebooks/${id}/access`);
export const setNotebookAccess = (id: string, access: NotebookAccess[]) => api.put<NotebookAccess[]>(`/notebooks/${id}/access`, access);
export const getNotebookSubjects = (id: string) => api.get<NotebookSubject[]>(`/notebooks/${id}/subjects`);

// Templates of a schedule's emails; empty sends the standard text.
export interface ScheduleMail { success: boolean; subject: string; text: string; success_subject: string; success_text: string; html: boolean }
export interface NotebookSchedule {
  id: string;
  notebook_id: string;
  user_id: string;
  name: string;
  cron_spec: string;
  enabled: boolean;
  published: boolean;
  inputs: Record<string, unknown>;
  // The service user it runs as and the published version approved for it.
  run_as: string;
  run_as_name: string;
  run_as_version: number;
  published_version: number;
  notify_emails: string[];
  notify_mail: ScheduleMail;
  // Its runs may change every row of a table.
  allow_every_row: boolean;
  // Attempts after a failed run, and when the next is due (0 for none).
  retries: number;
  retry_minutes: number;
  retry_at: number;
  // Hours without a completed run before it is told, 0 for never.
  alert_after_hours: number;
  last_success_at: number;
  overdue: boolean;
  last_run_id: string;
  last_run_at: number;
  last_error: string;
  last_run_status: string;
  next_run: number;
  notebook_name: string;
  notebook_path: string;
  username: string;
  created_at: number;
  updated_at: number;
}
export interface NotebookScheduleRequest { notebook_id: string; name: string; cron_spec: string; enabled: boolean; published: boolean; inputs: Record<string, unknown>; run_as: string; run_as_version: number; notify_emails: string[]; notify_mail: ScheduleMail; allow_every_row: boolean; retries: number; retry_minutes: number; alert_after_hours: number }

export const listNotebookSchedules = () => api.get<NotebookSchedule[]>('/notebook-schedules');
// The next times of a cron expression, with the offset of its time zone.
export const nextScheduleRuns = (cron: string, signal?: AbortSignal) => api.get<string[]>(`/notebook-schedules/next${qs({ cron })}`, signal);
export const createNotebookSchedule = (body: NotebookScheduleRequest) => api.post<NotebookSchedule>('/notebook-schedules', body);
export const updateNotebookSchedule = (id: string, body: NotebookScheduleRequest) => api.put<NotebookSchedule>(`/notebook-schedules/${id}`, body);
export const testScheduleMail = (body: NotebookScheduleRequest, success: boolean) => api.post('/notebook-schedules/test-mail', { ...body, success });
export const deleteNotebookSchedule = (id: string) => api.del(`/notebook-schedules/${id}`);
export const runNotebookSchedule = (id: string) => api.post<NotebookSchedule>(`/notebook-schedules/${id}/run`);

export function newCell(connectionId = '', index = 1, sql = ''): NotebookCell {
  return { id: crypto.randomUUID(), path: `cell${index}`, description: '', connection_id: connectionId, sql: sql || 'SELECT 1;', enabled: true, output: true, collapsed: false, template: false, write: false, max_rows: 0, dependencies: [] };
}

export function cellType(c: NotebookCell): NotebookCellType {
  return c.transfer ? 'transfer' : c.sink ? 'sink' : c.request ? 'request' : c.compare ? 'compare' : c.check ? 'check' : c.program ? 'program' : 'sql';
}

// takesSql tells a cell that runs SQL on its connection.
export function takesSql(c: NotebookCell): boolean {
  return !c.request && !c.compare && !c.check && !c.program && !c.sink?.from && !c.sink?.given && !c.transfer?.given;
}

// setCellType gives a cell the empty settings of a type; api is the HTTP
// connection a sink starts with.
export function setCellType(c: NotebookCell, type: NotebookCellType, api = '') {
  c.transfer = type === 'transfer' ? { connection_id: '', schema: '', table: '', wipe: false, batch: 100, skip_error: '', mappings: [] } : undefined;
  c.sink = type === 'sink' ? { connection_id: api, method: 'POST', path: '/', body: '{"rows": {{ .rows | json }}}', batch: 1000 } : undefined;
  c.request = type === 'request' ? { path: '/' } : undefined;
  c.compare = type === 'compare' ? { left: '', right: '', keys: [] } : undefined;
  c.check = type === 'check' ? { from: '', max: 100 } : undefined;
  c.program = type === 'program' ? { code: programStart } : undefined;
  c.write = type === 'transfer' || type === 'sink';
}

const programStart = `def run(ctx):
    # ctx.cells["name"]: rows of a cell read here, ctx.data: parameters
    # ctx.run("name", data={...}, rows=[...]): runs a cell chosen below
    # ctx.batches("name", size=1000, group_by="column"): loops over a large SQL cell
    # ctx.state["key"]: a value of your own, kept for the next run
    # ctx.email(to=[...], subject="...", text="...", attachments={"a.csv": csv.encode(rows)}, html="<p>...</p>")
    rows = []
    return rows
`;

export type NotebookTemplate = 'load' | 'batches' | 'table' | 'sync';

// templateCells builds the cells of a template, named so that they do not
// clash with those of the document.
export function templateCells(doc: NotebookDocument, template: NotebookTemplate, db = '', api = ''): NotebookCell[] {
  const used = new Set(doc.cells.map((c) => c.path));
  const cell = (path: string, type: NotebookCellType) => {
    let name = path;
    for (let i = 2; used.has(name); i++) name = `${path}${i}`;
    used.add(name);
    const c = newCell(type === 'sql' ? db : type === 'request' ? api : '');
    c.path = name;
    setCellType(c, type, api);
    if (type !== 'sql') c.sql = '';
    return c;
  };
  const source = cell('source', 'sql');
  source.sql = 'SELECT id, name\nFROM my_table;';
  if (template === 'load') {
    const push = cell('push', 'sink');
    Object.assign(push.sink!, { from: source.path, path: '/v1/items/bulk-import', body: '{"dry_run": {{ .data.dry_run }}, "items": {{ .rows | json }}}' });
    return [source, push];
  }
  if (template === 'table') {
    source.manual = true;
    const write = cell('write', 'transfer');
    write.manual = true;
    write.connection_id = '';
    Object.assign(write.transfer!, { given: true, table: 'target_table' });
    const main = cell('main', 'program');
    main.write = true;
    main.program = {
      calls: [source.path, write.path],
      code: `def run(ctx):
    written = 0
    for rows in ctx.batches("${source.path}", size=1000):
        for r in rows:
            # Change the row here; its keys are the columns of the target.
            r["name"] = r["name"].strip()
        res = ctx.run("${write.path}", rows=rows)
        if not res.ok:
            fail(res.error)
        written += res.count
        print("written", written)
    return [{"written": written}]
`,
    };
    return [source, write, main];
  }
  if (template === 'batches') {
    source.manual = true;
    const push = cell('push', 'sink');
    push.manual = true;
    Object.assign(push.sink!, { given: true, path: '/v1/items/bulk-import', body: '{"items": {{ .rows | json }}}' });
    const main = cell('main', 'program');
    main.write = true;
    main.program = {
      calls: [source.path, push.path],
      code: `def run(ctx):
    sent = 0
    for rows in ctx.batches("${source.path}", size=1000):
        items = [{"id": r["id"], "name": r["name"].strip()} for r in rows]
        res = ctx.run("${push.path}", rows=items)
        if not res.ok:
            fail("stopped after %d rows: %s" % (sent, res.error))
        sent += len(items)
    return [{"sent": sent}]
`,
    };
    return [source, push, main];
  }
  const service = cell('service', 'request');
  service.request = { path: '/v1/items', rows: 'items' };
  const extra = cell('extra', 'compare');
  extra.compare = { left: service.path, right: source.path, keys: ['id'] };
  const guard = cell('guard', 'check');
  guard.check = { from: extra.path, max: 100 };
  const remove = cell('remove_extra', 'sink');
  Object.assign(remove.sink!, { from: guard.path, method: 'DELETE', path: '/v1/items/{{ .row.id }}', body: '', batch: 1 });
  return [source, service, extra, guard, remove];
}
