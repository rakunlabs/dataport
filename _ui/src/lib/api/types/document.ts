// Document databases, such as MongoDB: collections of JSON documents, in
// MongoDB Extended JSON so ObjectIds and dates keep their type.

export interface DocIndex {
  name: string;
  keys: Record<string, unknown>;
  unique?: boolean;
}

export interface DocCollection {
  database: string;
  name: string;
  // collection, view or timeseries.
  type?: string;
  documents?: number;
  indexes?: DocIndex[];
  // Top-level fields of a sample of documents, with the types seen.
  fields?: { name: string; types: string[] }[];
}

export interface DocWriteResult {
  inserted_ids?: unknown[];
  matched: number;
  modified: number;
  deleted: number;
}
