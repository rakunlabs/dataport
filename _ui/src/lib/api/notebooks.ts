import { api, qs } from './client';
import type { ExecResult } from './types';

export interface NotebookCell {
  transfer?: NotebookTransfer;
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
}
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
export interface NotebookRunRequest { version: number; cell: string; background: boolean; data: Record<string, unknown>; preview: boolean; confirmations: Record<string, string> }

export const listNotebooks = () => api.get<Notebook[]>('/notebooks');
export const getNotebook = (id: string) => api.get<Notebook>(`/notebooks/${id}`);
export const createNotebook = (body: NotebookContent) => api.post<Notebook>('/notebooks', body);
export const updateNotebook = (id: string, body: NotebookContent & { version: number }) => api.put<Notebook>(`/notebooks/${id}`, body);
export const deleteNotebook = (id: string) => api.del(`/notebooks/${id}`);
export const publishNotebook = (id: string, version: number, publish: boolean) => api.post<Notebook>(`/notebooks/${id}/publish`, { version, publish });
export const runNotebook = (id: string, body: NotebookRunRequest, signal?: AbortSignal) => api.post<NotebookResult | NotebookRun>(`/notebooks/${id}/run`, body, signal);
export const listNotebookRuns = (id: string, offset: number, limit = 25) => api.get<NotebookRun[]>(`/notebooks/${id}/runs${qs({ limit, offset })}`);
export const listAllNotebookRuns = (f: NotebookRunFilter) =>
  api.get<{ items: NotebookRun[]; more: boolean }>(`/notebook-runs${qs({ ...f, mine: f.mine ? '1' : undefined })}`);
export const cancelNotebookRun = (id: string, runId: string) => api.post(`/notebooks/${id}/runs/${runId}/cancel`);
export const getNotebookAccess = (id: string) => api.get<NotebookAccess[]>(`/notebooks/${id}/access`);
export const setNotebookAccess = (id: string, access: NotebookAccess[]) => api.put<NotebookAccess[]>(`/notebooks/${id}/access`, access);
export const getNotebookSubjects = (id: string) => api.get<NotebookSubject[]>(`/notebooks/${id}/subjects`);

export interface NotebookSchedule {
  id: string;
  notebook_id: string;
  user_id: string;
  name: string;
  cron_spec: string;
  enabled: boolean;
  published: boolean;
  inputs: Record<string, unknown>;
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
export interface NotebookScheduleRequest { notebook_id: string; name: string; cron_spec: string; enabled: boolean; published: boolean; inputs: Record<string, unknown> }

export const listNotebookSchedules = () => api.get<NotebookSchedule[]>('/notebook-schedules');
export const createNotebookSchedule = (body: NotebookScheduleRequest) => api.post<NotebookSchedule>('/notebook-schedules', body);
export const updateNotebookSchedule = (id: string, body: NotebookScheduleRequest) => api.put<NotebookSchedule>(`/notebook-schedules/${id}`, body);
export const deleteNotebookSchedule = (id: string) => api.del(`/notebook-schedules/${id}`);
export const runNotebookSchedule = (id: string) => api.post<NotebookSchedule>(`/notebook-schedules/${id}/run`);

export function newCell(connectionId = '', index = 1, sql = ''): NotebookCell {
  return { id: crypto.randomUUID(), path: `cell${index}`, description: '', connection_id: connectionId, sql: sql || 'SELECT 1;', enabled: true, output: true, collapsed: false, template: false, write: false, max_rows: 0, dependencies: [] };
}
