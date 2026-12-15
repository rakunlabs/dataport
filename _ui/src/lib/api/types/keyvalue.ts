// Key-value databases, such as Redis: numbered databases of keys, each
// holding a string, hash, list, set, sorted set or stream.

export interface KVDatabase {
  index: number;
  keys: number;
}

export interface KeyInfo {
  key: string;
  type: string;
  // Milliseconds to live; -1 for none.
  ttl: number;
}

export interface ZMember {
  member: string;
  score: number;
}

export interface StreamEntry {
  id: string;
  fields: Record<string, unknown>;
}

export interface KVValue {
  key: string;
  type: string;
  ttl: number;
  // Bytes of a string, elements of the rest.
  length: number;
  value: string | Record<string, string> | string[] | ZMember[] | StreamEntry[] | null;
  truncated?: boolean;
  // A string that was not UTF-8, in base64.
  binary?: boolean;
}
