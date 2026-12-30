// The databases dataport can connect to, as the connection picker shows them.
// A server reports which of them its build supports; the rest show as
// unavailable with the reason.

export type DbCategory = 'relational' | 'analytics' | 'document' | 'widecolumn' | 'keyvalue' | 'vector' | 'embedded' | 'generic';

export interface DbKind {
  type: string;
  label: string;
  category: DbCategory;
  // Shown under the name in the picker.
  hint: string;
  // Extra words the picker search matches, such as compatible products.
  aliases: string[];
  // Products that speak this protocol, listed under the name.
  compatible?: string;
}

export const categories: { key: DbCategory; labelKey: string }[] = [
  { key: 'relational', labelKey: 'picker.relational' },
  { key: 'analytics', labelKey: 'picker.analytics' },
  { key: 'document', labelKey: 'picker.document' },
  { key: 'widecolumn', labelKey: 'picker.widecolumn' },
  { key: 'keyvalue', labelKey: 'picker.keyvalue' },
  { key: 'vector', labelKey: 'picker.vector' },
  { key: 'embedded', labelKey: 'picker.embedded' },
  { key: 'generic', labelKey: 'picker.generic' },
];

export const kinds: DbKind[] = [
  {
    type: 'postgres',
    label: 'PostgreSQL',
    category: 'relational',
    hint: 'picker.hint.postgres',
    aliases: ['pg', 'postgresql', 'cockroachdb', 'yugabyte', 'timescale', 'neon', 'supabase', 'redshift', 'aurora'],
    compatible: 'CockroachDB, YugabyteDB, TimescaleDB, Neon, Supabase',
  },
  {
    type: 'mysql',
    label: 'MySQL',
    category: 'relational',
    hint: 'picker.hint.mysql',
    aliases: ['tidb', 'planetscale', 'vitess', 'singlestore', 'doris', 'starrocks', 'aurora'],
    compatible: 'TiDB, PlanetScale, Vitess, Doris, StarRocks',
  },
  { type: 'mariadb', label: 'MariaDB', category: 'relational', hint: 'picker.hint.mariadb', aliases: ['maria'] },
  { type: 'mssql', label: 'SQL Server', category: 'relational', hint: 'picker.hint.mssql', aliases: ['sqlserver', 'azure sql', 'microsoft', 'tsql'] },
  { type: 'oracle', label: 'Oracle', category: 'relational', hint: 'picker.hint.oracle', aliases: ['plsql', 'ora', 'autonomous'] },
  { type: 'clickhouse', label: 'ClickHouse', category: 'analytics', hint: 'picker.hint.clickhouse', aliases: ['ch', 'olap'] },
  { type: 'trino', label: 'Trino', category: 'analytics', hint: 'picker.hint.trino', aliases: ['presto', 'starburst', 'athena', 'hive', 'iceberg'], compatible: 'Presto, Starburst' },
  { type: 'databricks', label: 'Databricks', category: 'analytics', hint: 'picker.hint.databricks', aliases: ['spark', 'delta', 'lakehouse', 'unity catalog', 'warehouse'] },
  {
    type: 'mongodb',
    label: 'MongoDB',
    category: 'document',
    hint: 'picker.hint.mongodb',
    aliases: ['mongo', 'document', 'nosql', 'atlas', 'ferretdb', 'documentdb', 'cosmos', 'bson'],
    compatible: 'MongoDB Atlas, FerretDB, Amazon DocumentDB, Azure Cosmos DB',
  },
  {
    type: 'cassandra',
    label: 'Cassandra',
    category: 'widecolumn',
    hint: 'picker.hint.cassandra',
    aliases: ['cql', 'apache cassandra', 'keyspaces', 'astra', 'datastax', 'cosmos', 'wide column', 'nosql'],
    compatible: 'Amazon Keyspaces, DataStax Astra, Azure Cosmos DB for Cassandra',
  },
  { type: 'scylladb', label: 'ScyllaDB', category: 'widecolumn', hint: 'picker.hint.scylladb', aliases: ['scylla', 'cql', 'cassandra', 'wide column', 'nosql'] },
  {
    type: 'dynamodb',
    label: 'DynamoDB',
    category: 'document',
    hint: 'picker.hint.dynamodb',
    aliases: ['aws', 'amazon', 'dynamo', 'nosql', 'partiql', 'document', 'key value'],
    compatible: 'DynamoDB Local, ScyllaDB Alternator',
  },
  {
    type: 'redis',
    label: 'Redis',
    category: 'keyvalue',
    hint: 'picker.hint.redis',
    aliases: ['cache', 'key value', 'kv', 'elasticache', 'memorystore', 'upstash', 'dragonfly', 'keydb', 'garnet'],
    compatible: 'Amazon ElastiCache, Azure Cache, Upstash, Dragonfly, KeyDB',
  },
  { type: 'valkey', label: 'Valkey', category: 'keyvalue', hint: 'picker.hint.valkey', aliases: ['cache', 'key value', 'kv', 'redis', 'elasticache', 'memorystore'] },
  { type: 'qdrant', label: 'Qdrant', category: 'vector', hint: 'picker.hint.qdrant', aliases: ['vector', 'embedding', 'rag', 'similarity', 'qdrant cloud'] },
  { type: 'milvus', label: 'Milvus', category: 'vector', hint: 'picker.hint.milvus', aliases: ['vector', 'embedding', 'rag', 'similarity', 'zilliz'], compatible: 'Zilliz Cloud' },
  {
    type: 'elasticsearch',
    label: 'Elasticsearch',
    category: 'vector',
    hint: 'picker.hint.elasticsearch',
    aliases: ['vector', 'embedding', 'knn', 'elastic', 'search', 'es', 'elastic cloud'],
  },
  { type: 'chroma', label: 'Chroma', category: 'vector', hint: 'picker.hint.chroma', aliases: ['chromadb', 'vector', 'embedding', 'rag', 'chroma cloud'] },
  { type: 'pinecone', label: 'Pinecone', category: 'vector', hint: 'picker.hint.pinecone', aliases: ['vector', 'embedding', 'rag', 'similarity', 'serverless'] },
  { type: 'opensearch', label: 'OpenSearch', category: 'vector', hint: 'picker.hint.opensearch', aliases: ['vector', 'embedding', 'knn', 'search', 'aws opensearch'] },
  { type: 'duckdb', label: 'DuckDB', category: 'embedded', hint: 'picker.hint.duckdb', aliases: ['duck', 'parquet', 'olap'] },
  { type: 'sqlite', label: 'SQLite', category: 'embedded', hint: 'picker.hint.sqlite', aliases: ['sqlite3', 'lite'] },
  { type: 'http', label: 'HTTP API', category: 'generic', hint: 'picker.hint.http', aliases: ['rest', 'api', 'json', 'webhook', 'service'] },
  {
    type: 'odbc',
    label: 'ODBC',
    category: 'generic',
    hint: 'picker.hint.odbc',
    aliases: ['ingres', 'db2', 'informix', 'teradata', 'hana', 'sybase', 'progress', 'vertica', 'netezza', 'dsn'],
    compatible: 'Ingres, DB2, Informix, Teradata, SAP HANA',
  },
];

// How a vector database writes a filter: a JSON object (Qdrant's
// conditions, the Elasticsearch query DSL) or an expression (Milvus).
// Chroma scores are distances, so its threshold is a maximum.
export function vectorFilter(type: string): { expr: boolean; example: string; distance?: boolean } {
  if (type === 'milvus') return { expr: true, example: 'lang == "en" and year > 2020' };
  if (type === 'chroma') return { expr: false, example: '{"lang": "en"}', distance: true };
  if (type === 'pinecone') return { expr: false, example: '{"lang": {"$eq": "en"}}' };
  if (type === 'elasticsearch' || type === 'opensearch') return { expr: false, example: '{"term": {"lang": "en"}}' };
  return { expr: false, example: '{"must": [{"key": "lang", "match": {"value": "en"}}]}' };
}

// docFeatures are what the document workspace offers on a database:
// MongoDB aggregates and filters with JSON; DynamoDB runs PartiQL, filters
// with conditions and keys items by their primary key.
export function docFeatures(type: string): { aggregate: boolean; statement: boolean; sort: boolean; byFilter: boolean; filterExample: string } {
  if (type === 'dynamodb') return { aggregate: false, statement: true, sort: false, byFilter: false, filterExample: `status = 'open' AND total > 10   ·   {"customer": "ada"}` };
  return { aggregate: true, statement: false, sort: true, byFilter: true, filterExample: '{"status": "active", "age": {"$gt": 30}}' };
}

export function kind(type: string): DbKind | undefined {
  return kinds.find((k) => k.type === type);
}

export function dbLabel(type: string): string {
  return kind(type)?.label ?? type;
}

export function matches(k: DbKind, query: string): boolean {
  const q = query.trim().toLowerCase();
  if (!q) return true;
  return [k.type, k.label, ...k.aliases].some((v) => v.toLowerCase().includes(q));
}
