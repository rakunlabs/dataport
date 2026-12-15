import { api } from '@/lib/api/client';
import type { DocCollection, DocWriteResult } from '@/lib/api/types';

// The database and collection go in the query: collection names may hold
// dots and slashes.
const path = (conn: string, op: string, database: string, collection: string) =>
  `/connections/${conn}/document/${op}?database=${encodeURIComponent(database)}&collection=${encodeURIComponent(collection)}`;

export interface FindBody {
  filter?: unknown;
  projection?: unknown;
  sort?: unknown;
  limit: number;
  cursor?: string;
}

export interface UpdateBody {
  filter: unknown;
  update?: unknown;
  replace?: unknown;
  many?: boolean;
}

export const documentApi = {
  collections: (conn: string) => api.get<DocCollection[]>(`/connections/${conn}/document/collections`),
  collection: (conn: string, db: string, name: string) => api.get<DocCollection>(path(conn, 'collection', db, name)),
  find: (conn: string, db: string, name: string, body: FindBody) => api.post<{ documents: unknown[]; next: string }>(path(conn, 'find', db, name), body),
  count: (conn: string, db: string, name: string, filter?: unknown) => api.post<{ count: number }>(path(conn, 'count', db, name), { filter }),
  aggregate: (conn: string, db: string, name: string, pipeline: unknown[], limit: number, confirm = false) =>
    api.post<{ documents: unknown[] }>(path(conn, 'aggregate', db, name), { pipeline, limit, confirm }),
  insert: (conn: string, db: string, name: string, documents: unknown[], confirm = false) =>
    api.post<DocWriteResult>(path(conn, 'insert', db, name), { documents, confirm }),
  update: (conn: string, db: string, name: string, body: UpdateBody, confirm = false) =>
    api.post<DocWriteResult>(path(conn, 'update', db, name), { ...body, confirm }),
  statement: (conn: string, statement: string, limit: number, cursor?: string, confirm = false) =>
    api.post<{ documents: unknown[]; next: string; write: boolean }>(`/connections/${conn}/document/statement`, { statement, limit, cursor, confirm }),
  remove: (conn: string, db: string, name: string, filter: unknown, many: boolean, confirm = false) =>
    api.post<DocWriteResult>(path(conn, 'delete', db, name), { filter, many, confirm }),
};
