// Vector databases, such as Qdrant: collections of points, each with a
// vector and a JSON payload.

export interface VectorParams {
  // Empty for the single unnamed vector of a collection.
  name: string;
  size: number;
  distance: string;
  sparse?: boolean;
}

export interface VectorCollection {
  name: string;
  status?: string;
  points?: number;
  vectors?: VectorParams[];
  // Indexed payload fields.
  payload?: { name: string; type: string }[];
}

export interface VectorPoint {
  id: string | number;
  payload?: Record<string, unknown>;
  vector?: number[] | Record<string, unknown>;
  score?: number;
}
