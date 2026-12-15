import { untrack } from 'svelte';
import { api, qs } from '@/lib/api/client';
import type { ColumnInfo, ConnectionView, DbObject, Routine, TableStructure } from '@/lib/api/types';
import { withCredentials } from '@/lib/stores/credentials.svelte';
import { errorMessage } from '@/lib/stores/toast.svelte';
import { persist } from '@/lib/stores/workspace/persist';
import { connection, docKey, isDocument, isKeyValue, isVector, ws, type TreeNode } from '@/lib/stores/workspace/state.svelte';
import { vectorApi } from '@/lib/api/vector';
import { documentApi } from '@/lib/api/document';
import { kvApi } from '@/lib/api/keyvalue';

export async function loadConnections() {
  try {
    ws.connections = await api.get<ConnectionView[]>('/connections');
    ws.connectionsError = '';
  } catch (e) {
    ws.connectionsError = errorMessage(e);
  } finally {
    ws.connectionsLoaded = true;
  }
}

// Reload forces a load; 'failed' retries a failed node but keeps a loaded one.
type Reload = boolean | 'failed';

// Loads in progress, so a second caller can wait for the same one.
const inflight = new WeakMap<object, Map<string, Promise<void>>>();

// The newest load of each key: a forced reload, or a node dropped while a
// load runs, makes the older answer stale, and only the newest one writes.
let generation = 0;
const latest = new WeakMap<object, Map<string, number>>();

function stamp(map: object, key: string): number {
  let m = latest.get(map);
  if (!m) latest.set(map, (m = new Map()));
  m.set(key, ++generation);
  return generation;
}

// forgetNode drops a node; a load still running for it does not bring it back.
function forgetNode(map: Record<string, unknown>, key: string) {
  delete map[key];
  stamp(map, key);
  inflight.get(map)?.delete(key);
}

// loadNode is called from effects: it reads the node untracked, so writing
// it does not rerun the caller. A failed node loads again only when forced,
// or with 'failed', which callers pass on an explicit open.
async function loadNode<T>(map: Record<string, TreeNode<T>>, key: string, fetcher: () => Promise<T[]>, force: Reload = false) {
  const node = untrack(() => map[key]);
  if (node?.loading && force !== true) return inflight.get(map)?.get(key);
  if (node && !node.loading && force !== true && (node.loaded || (node.error && force !== 'failed'))) return;
  const gen = stamp(map, key);
  const current = () => latest.get(map)?.get(key) === gen;
  map[key] = { loading: true, loaded: false, error: '', items: node?.items ?? [] };
  const run = (async () => {
    try {
      const items = await fetcher();
      if (current()) map[key] = { loading: false, loaded: true, error: '', items };
    } catch (e) {
      if (current()) map[key] = { loading: false, loaded: false, error: errorMessage(e), items: [] };
    }
  })();
  let pending = inflight.get(map);
  if (!pending) inflight.set(map, (pending = new Map()));
  pending.set(key, run);
  try {
    await run;
  } finally {
    if (pending.get(key) === run) pending.delete(key);
  }
}

// loadSchemas lists a connection's schemas; for a vector or document
// database, its collections, which take the place of schemas in the tree.
export function loadSchemas(connId: string, force: Reload = false) {
  // A key-value database lists its numbered databases.
  if (isKeyValue(connection(connId))) {
    return loadNode(ws.schemas, connId, () => withCredentials(connId, () => kvApi.databases(connId)).then((list) => list.map((d) => String(d.index))), force);
  }
  if (isDocument(connection(connId))) {
    return loadNode(ws.schemas, connId, () =>
      withCredentials(connId, () => documentApi.collections(connId)).then((list) => list.map((c) => docKey(c.database, c.name))), force);
  }
  if (isVector(connection(connId))) {
    return loadNode(ws.schemas, connId, () =>
      withCredentials(connId, () => vectorApi.collections(connId)).then((list) => list.map((c) => c.name).sort()), force);
  }
  return loadNode(ws.schemas, connId, () => withCredentials(connId, () => api.get<string[]>(`/connections/${connId}/schemas`)), force);
}

export function loadObjects(connId: string, schema: string, force: Reload = false) {
  return loadNode(ws.objects, `${connId}|${schema}`, () =>
    withCredentials(connId, () => api.get<DbObject[]>(`/connections/${connId}/objects${qs({ schema })}`)), force);
}

export function loadRoutines(connId: string, schema: string, force: Reload = false) {
  return loadNode(ws.routines, `${connId}|${schema}`, () =>
    withCredentials(connId, () => api.get<Routine[]>(`/connections/${connId}/routines${qs({ schema })}`)), force);
}

export function loadDefinition(connId: string, schema: string, r: Routine): Promise<string> {
  return withCredentials(connId, () =>
    api.get<{ definition: string }>(`/connections/${connId}/definition${qs({ schema, name: r.name, kind: r.kind, signature: r.signature })}`),
  ).then((d) => d.definition);
}

export function loadColumns(connId: string, schema: string, table: string, force: Reload = false) {
  return loadNode(ws.columns, `${connId}|${schema}|${table}`, () =>
    withCredentials(connId, () => api.get<ColumnInfo[]>(`/connections/${connId}/columns${qs({ schema, table })}`)), force);
}

// Structures are cached per table until the tab asks for a refresh.
const structures = new Map<string, Promise<TableStructure>>();

export function loadStructure(connId: string, schema: string, table: string, force = false): Promise<TableStructure> {
  const key = `${connId}|${schema}|${table}`;
  let p = force ? undefined : structures.get(key);
  if (!p) {
    p = withCredentials(connId, () => api.get<TableStructure>(`/connections/${connId}/structure${qs({ schema, table })}`));
    p.catch(() => structures.delete(key));
    structures.set(key, p);
  }
  return p;
}

function forgetStructures(prefix: string) {
  for (const key of structures.keys()) if (key.startsWith(prefix)) structures.delete(key);
}

// refreshSchema reloads the objects of one schema.
export function refreshSchema(connId: string, schema: string) {
  const prefix = `${connId}|${schema}|`;
  forgetStructures(prefix);
  for (const key of Object.keys(ws.columns)) if (key.startsWith(prefix)) forgetNode(ws.columns, key);
  return Promise.all([loadObjects(connId, schema, true), loadRoutines(connId, schema, true)]);
}

export function refreshConnection(connId: string) {
  forgetStructures(connId + '|');
  for (const m of [ws.objects, ws.columns, ws.routines] as Record<string, unknown>[]) {
    for (const key of Object.keys(m)) if (key.startsWith(connId + '|')) forgetNode(m, key);
  }
  return loadSchemas(connId, true);
}

export function toggle(key: string, value?: boolean) {
  ws.expanded[key] = value ?? !ws.expanded[key];
  if (!key.includes('|')) persist();
}

// setSelfReadOnly lets the user use a writable connection read-only, in
// the workspace, notebooks and MCP alike, or allow writes again.
export async function setSelfReadOnly(connId: string, readOnly: boolean) {
  await api.put(`/connections/${connId}/read-only`, { read_only: readOnly });
  await loadConnections();
}

// disconnect lets the server close the sessions it holds for the
// connection and folds its tree, so nothing stays connected.
export async function disconnect(connId: string) {
  await api.post(`/connections/${connId}/disconnect`);
  dropConnectionCache(connId);
}

// dropConnectionCache folds a connection's tree and forgets all it loaded,
// as after a change of the account it reads with.
export function dropConnectionCache(connId: string) {
  ws.expanded[connId] = false;
  for (const key of Object.keys(ws.expanded)) if (key.startsWith(connId + '|')) delete ws.expanded[key];
  forgetStructures(connId + '|');
  for (const m of [ws.objects, ws.columns, ws.routines] as Record<string, unknown>[]) {
    for (const key of Object.keys(m)) if (key.startsWith(connId + '|')) forgetNode(m, key);
  }
  forgetNode(ws.schemas, connId);
  persist();
}
