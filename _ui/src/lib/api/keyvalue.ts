import { api } from '@/lib/api/client';
import type { KeyInfo, KVDatabase, KVValue } from '@/lib/api/types';

const path = (conn: string, op: string, db: number) => `/connections/${conn}/kv/${op}?db=${db}`;

export interface ScanBody {
  pattern?: string;
  type?: string;
  cursor?: string;
  limit: number;
}

export interface SetBody {
  key: string;
  type: string;
  value: unknown;
  // Seconds; omitted keeps the key's expiry, 0 removes it.
  ttl?: number;
  // Refuse a key that exists.
  new?: boolean;
}

export const kvApi = {
  databases: (conn: string) => api.get<KVDatabase[]>(`/connections/${conn}/kv/databases`),
  scan: (conn: string, db: number, body: ScanBody) => api.post<{ keys: KeyInfo[]; next: string }>(path(conn, 'scan', db), body),
  get: (conn: string, db: number, key: string) => api.post<KVValue>(path(conn, 'get', db), { key }),
  set: (conn: string, db: number, body: SetBody, confirm = false) => api.post<{ ok: boolean }>(path(conn, 'set', db), { ...body, confirm }),
  expire: (conn: string, db: number, key: string, ttl: number, confirm = false) =>
    api.post<{ ok: boolean }>(path(conn, 'expire', db), { key, ttl, confirm }),
  remove: (conn: string, db: number, keys: string[], confirm = false) => api.post<{ deleted: number }>(path(conn, 'delete', db), { keys, confirm }),
  command: (conn: string, db: number, command: string, confirm = false) =>
    api.post<{ reply: unknown; write: boolean }>(path(conn, 'command', db), { command, confirm }),
};
