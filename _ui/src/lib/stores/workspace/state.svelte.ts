import type { ColumnInfo, ConnectionView, DbObject, ExecResult, ProcessList, Routine, SavedQuery } from '@/lib/api/types';
import type { EditState } from '@/lib/stores/edits.svelte';
import type { Notebook, NotebookResult } from '@/lib/api/notebooks';

export type TabKind = 'query' | 'table' | 'settings' | 'diagram' | 'docs' | 'docsHub' | 'processes' | 'users' | 'notebooks' | 'notebook' | 'vector';

export interface Tab {
  notebook?: Notebook;
  notebookResult?: NotebookResult;
  notebookAbort?: AbortController;
  notebookInput?: string;
  id: string;
  kind: TabKind;
  // A diagram drawn from the saved documentation rather than the live
  // catalog, so readers without a database account see it too.
  fromDocs?: boolean;
  title: string;
  connectionId: string;
  schema: string;
  table: string;
  sql: string;
  savedId: string;
  dirty: boolean;
  running: boolean;
  // When the run in progress started (ms), and whether a stop was asked.
  runStartedAt: number;
  cancelling: boolean;
  queryId: string;
  result: ExecResult | null;
  error: string;
  activeResult: number;
  // Table browser state.
  where: string;
  orderBy: string;
  limit: number;
  offset: number;
  // hasMore is true when the page read one row more than it shows.
  hasMore: boolean;
  // The rows a table tab's filter matches, once counted; dropped when the
  // filter changes.
  total?: { count?: number; running?: boolean; error?: string; queryId?: string; where?: string };
  edit: EditState;
  view: 'data' | 'structure' | 'ddl';
  // How a result shows its rows: the grid, or one row as columns and values.
  layout?: 'grid' | 'record';
  // The results are folded down to their tab bar; the editor keeps the
  // room until they are opened again, at the height they had.
  resultsMinimized?: boolean;
  // The rows and columns selected in the result, for the assistant.
  gridSelection?: { rows: number[]; cols: number[] };
  // Rows asked for per statement: 0 is the connection's default, -1 all
  // the server allows.
  maxRows: number;
  // Time limit in seconds for a run: -1 is the connection's, 0 none.
  timeoutSec: number;
  // Manual transaction: runs share one transaction, identified by txId,
  // until the user commits or rolls it back. txOpen is what the server
  // last said; txStatements counts what ran in it.
  manualTx: boolean;
  txId: string;
  txOpen: boolean;
  txStatements: number;
  txEnding: boolean;
  // A process list tab's last list and filters, kept while other tabs are
  // shown so coming back does not read the list again. Not persisted.
  processes?: ProcessView;
  // A vector collection tab's queries and results; not persisted.
  vector?: VectorView;
}

export interface VectorView {
  mode: 'browse' | 'search';
  filter: string;
  limit: number;
  withVectors: boolean;
  // Search by a typed vector, or by a stored point's id.
  by: 'vector' | 'id';
  query: string;
  using: string;
  threshold: string;
  points: import('@/lib/api/types').VectorPoint[];
  // Offset of the next browse page; null after the last.
  next: unknown;
  ran: boolean;
  count?: number;
}

export interface ProcessView {
  data: ProcessList | null;
  filter: string;
  hideIdle: boolean;
  mine: boolean;
  // Seconds between refreshes; 0 is off.
  every: number;
  sort: { col: number; desc: boolean };
}

export interface TreeNode<T> {
  loading: boolean;
  loaded: boolean;
  error: string;
  items: T[];
}

export const ws = $state({
  connections: [] as ConnectionView[],
  connectionsLoaded: false,
  connectionsError: '',
  tabs: [] as Tab[],
  activeId: '',
  // Keys: connection id, "conn|schema", "conn|schema|table".
  expanded: {} as Record<string, boolean>,
  schemas: {} as Record<string, TreeNode<string>>,
  objects: {} as Record<string, TreeNode<DbObject>>,
  columns: {} as Record<string, TreeNode<ColumnInfo>>,
  routines: {} as Record<string, TreeNode<Routine>>,
  saved: [] as SavedQuery[],
  rightPanel: '' as '' | 'history' | 'saved' | 'running',
  // Section shown in the settings tab.
  settingsSection: 'appearance',
});

let tabSeq = 0;

export function newId(): string {
  tabSeq++;
  return `${Date.now().toString(36)}-${tabSeq}`;
}

export function connection(id: string): ConnectionView | undefined {
  return ws.connections.find((c) => c.id === id);
}

// Connections an admin keeps out of the workspace lists, such as
// notebook-only ones, still open in notebooks.
export function workspaceConnections(): ConnectionView[] {
  return ws.connections.filter((c) => !c.hide_workspace && !c.notebook_only);
}

// isVector tells a vector database, which opens collections instead of SQL.
export function isVector(c: ConnectionView | undefined): boolean {
  return c?.kind === 'vector';
}

// sqlConnections are the workspace connections that run SQL.
export function sqlConnections(): ConnectionView[] {
  return workspaceConnections().filter((c) => !isVector(c));
}

export function notebookConnections(): ConnectionView[] {
  return ws.connections.filter((c) => !c.hide_notebooks && !isVector(c));
}

export function mcpConnections(): ConnectionView[] {
  return ws.connections.filter((c) => !c.hide_mcp && !c.notebook_only);
}

export function activeTab(): Tab | undefined {
  return ws.tabs.find((t) => t.id === ws.activeId);
}

export function findTab(id: string): Tab | undefined {
  return ws.tabs.find((t) => t.id === id);
}
