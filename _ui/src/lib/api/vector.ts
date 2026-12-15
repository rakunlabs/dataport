import { api } from '@/lib/api/client';
import type { VectorCollection, VectorPoint } from '@/lib/api/types';

// The collection goes in the query: names may hold a slash, as Pinecone's
// index/namespace.
const path = (conn: string, op: string, collection: string) => `/connections/${conn}/vector/${op}?collection=${encodeURIComponent(collection)}`;

export interface ScrollBody {
  filter?: unknown;
  limit: number;
  offset?: unknown;
  with_vectors?: boolean;
}

export interface SearchBody {
  vector?: number[];
  id?: string | number;
  using?: string;
  filter?: unknown;
  limit: number;
  score_threshold?: number;
  with_vectors?: boolean;
}

export const vectorApi = {
  collections: (conn: string) => api.get<VectorCollection[]>(`/connections/${conn}/vector/collections`),
  collection: (conn: string, name: string) => api.get<VectorCollection>(path(conn, 'collection', name)),
  scroll: (conn: string, name: string, body: ScrollBody) => api.post<{ points: VectorPoint[]; next: unknown }>(path(conn, 'scroll', name), body),
  search: (conn: string, name: string, body: SearchBody) => api.post<{ points: VectorPoint[] }>(path(conn, 'search', name), body),
  count: (conn: string, name: string, filter?: unknown) => api.post<{ count: number }>(path(conn, 'count', name), { filter }),
  upsert: (conn: string, name: string, points: VectorPoint[], confirm = false) =>
    api.post<{ written: number }>(path(conn, 'upsert', name), { points, confirm }),
  remove: (conn: string, name: string, body: { ids?: (string | number)[]; filter?: unknown }, confirm = false) =>
    api.post<{ ok: boolean }>(path(conn, 'delete', name), { ...body, confirm }),
};
