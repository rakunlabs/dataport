import type { ColumnInfo, ConnectionView, DbObject, ExecResult, ProcessList, Routine, SavedQuery } from '@/lib/api/types';
import type { EditState } from '@/lib/stores/edits.svelte';
import type { Notebook, NotebookResult } from '@/lib/api/notebooks';

export type TabKind = 'query' | 'table' | 'settings' | 'diagram' | 'docs' | 'docsHub' | 'processes' | 'users' | 'notebooks' | 'notebook' | 'vector' | 'document' | 'keyvalue';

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
  // A document collection tab's queries and results; not persisted.
  document?: DocumentView;
  // A key-value database tab's scan, open key and commands; not persisted.
  keyvalue?: KeyValueView;
}

export interface KeyValueView {
  pattern: string;
  type: string;
  keys: import('@/lib/api/types').KeyInfo[];
  // Cursor of the next scan page; empty after the last.
  next: string;
  ran: boolean;
  selected: string;
  command: string;
  // The commands run in the tab, newest last.
  history: { command: string; reply?: unknown; error?: string }[];
}

export interface DocumentView {
  mode: 'find' | 'aggregate' | 'statement';
  // A PartiQL statement, on databases that run them.
  statement?: string;
  filter: string;
  projection: string;
  sort: string;
  pipeline: string;
  limit: number;
  documents: unknown[];
  // Cursor of the next page; empty after the last.
  next: string;
  ran: boolean;
  count?: number;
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
  // A connection to copy into the user's own, picked in the workspace; the
  // settings page opens the form for it and clears it.
  cloneConnection: '',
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
  return ws.connections.filter((c) => !c.hide_workspace && !c.notebook_only && c.kind !== 'http');
}

// isVector tells a vector database, which opens collections instead of SQL.
export function isVector(c: ConnectionView | undefined): boolean {
  return c?.kind === 'vector';
}

// isDocument tells a document database such as MongoDB, which opens
// collections of documents instead of SQL.
export function isDocument(c: ConnectionView | undefined): boolean {
  return c?.kind === 'document';
}

// A document collection is keyed in the tree as database.collection;
// database names hold no dot, so the first one splits them. A database
// without databases (DynamoDB) keys a table as .table, so a dot in its
// name splits nothing.
export function docKey(database: string, collection: string): string {
  return `${database}.${collection}`;
}

export function splitDocKey(key: string): { database: string; collection: string } {
  const i = key.indexOf('.');
  return i < 0 ? { database: '', collection: key } : { database: key.slice(0, i), collection: key.slice(i + 1) };
}

// docLabel leaves out the database a connection is fixed to, or has none.
export function docLabel(c: ConnectionView | undefined, key: string): string {
  const { database, collection } = splitDocKey(key);
  return !database || (c?.database && c.database === database) ? collection : key;
}

// isKeyValue tells a key-value database such as Redis, which opens its
// numbered databases of keys instead of SQL.
export function isKeyValue(c: ConnectionView | undefined): boolean {
  return c?.kind === 'keyvalue';
}

// isSQL tells a database that runs SQL; the others open in a workspace of
// their kind.
export function isSQL(c: ConnectionView | undefined): boolean {
  return !c?.kind || c.kind === 'sql';
}

// sqlConnections are the workspace connections that run SQL.
export function sqlConnections(): ConnectionView[] {
  return workspaceConnections().filter((c) => isSQL(c));
}

export function notebookConnections(): ConnectionView[] {
  return ws.connections.filter((c) => !c.hide_notebooks && isSQL(c));
}

// httpConnections are the HTTP APIs notebook cells read from and send to.
export function httpConnections(): ConnectionView[] {
  return ws.connections.filter((c) => !c.hide_notebooks && c.kind === 'http');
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
