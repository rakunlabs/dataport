export interface ConnectionView {
  id: string;
  name: string;
  description: string;
  db_type: string;
  database: string;
  color: string;
  read_only: boolean;
  // The user's grants allow writes; self_read_only is set while they chose
  // to use the connection read-only anyway.
  can_write?: boolean;
  self_read_only?: boolean;
  production: boolean;
  max_rows: number;
  timeout_ms: number;
  // Set when users sign in with their own database account.
  user_credentials?: boolean;
  credential_user?: string;
  // Own-account connections: the connection's effective limits and the
  // user's overrides.
  limits?: Limits;
  my_limits?: Limits;
  // sql, vector for a vector database such as Qdrant, document for a
  // document database such as MongoDB, or keyvalue for one such as Redis.
  kind?: 'sql' | 'vector' | 'document' | 'keyvalue' | 'http';
  // Rows can be edited in the grid; needs transactions.
  editable?: boolean;
  // A query tab may keep a transaction open over several runs.
  manual_tx?: boolean;
  // What the execution plan dialog offers; absent without plans.
  explain?: import('@/lib/api/types/query').ExplainSupport;
  // Most rows one statement may return; 0 means no limit.
  max_rows_limit?: number;
  // Longest time limit a run may have; 0 means runs may have none.
  max_timeout_ms?: number;
  // A connection the user created for themselves.
  personal?: boolean;
  // Where an admin lets the connection show up.
  hide_workspace?: boolean;
  hide_notebooks?: boolean;
  hide_mcp?: boolean;
  // Usable in notebook cells only.
  notebook_only?: boolean;
  // The user may copy it into their own connections.
  allow_clone?: boolean;
}

// Pool settings; 0 or a missing field means "use the default".
export interface Limits {
  max_open?: number;
  max_idle?: number;
  max_lifetime_sec?: number;
  max_idle_time_sec?: number;
}

export interface Access {
  subject_type: 'user' | 'group';
  subject_id: string;
  read_only: boolean;
}

export interface Connection {
  id: string;
  name: string;
  description: string;
  db_type: string;
  host: string;
  port: number;
  database: string;
  username: string;
  has_password: boolean;
  // The SOCKS5 proxy the connection goes through, its password masked.
  proxy?: string;
  options: Record<string, string>;
  color: string;
  read_only: boolean;
  production: boolean;
  user_credentials: boolean;
  limits: Limits;
  max_rows: number;
  timeout_ms: number;
  // The user who created a personal connection; empty for shared ones.
  owner_id: string;
  hide_workspace: boolean;
  hide_notebooks: boolean;
  hide_mcp: boolean;
  notebook_only: boolean;
  // Users with access may copy it into their own connections.
  allow_clone?: boolean;
  created_at: number;
  updated_at: number;
  access: Access[];
}

export interface PersonalConnectionList {
  // Users may create their own connections.
  enabled: boolean;
  // They may also open database files.
  files: boolean;
  connections: Connection[];
}

export type DriverTarget = 'network' | 'file' | 'dsn';

export interface DriverInfo {
  type: string;
  // sql, or vector for a vector database.
  kind?: string;
  // A cloud service with a fixed address, which needs no host.
  host_optional?: boolean;
  default_port: number;
  target: DriverTarget;
  transactional: boolean;
  // False when this dataport build lacks the driver (ODBC, DuckDB need cgo).
  available: boolean;
  // Set when the database can be reached through a SOCKS5 proxy.
  proxy?: boolean;
  // Set when extra driver parameters can be given in the "params" option.
  params?: boolean;
}

export interface DriverList {
  drivers: DriverInfo[];
  files_enabled: boolean;
  odbc_dialects: string[];
}
