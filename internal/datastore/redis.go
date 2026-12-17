package datastore

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/redis/go-redis/v9"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	for _, t := range []string{"redis", "valkey"} {
		RegisterKeyValue(KeyValueType{Type: t, DefaultPort: 6379, Check: checkRedis, Open: openRedis})
	}
}

// Redis and Valkey, standalone or behind a proxy that looks like one (a
// cluster's single endpoint, as cloud services give). The database field
// is the database number shown first (0 when empty); username is an ACL
// user, or empty for the default one with a password alone.
//
// Keys are listed with SCAN, so a large keyspace is read a page at a time
// without blocking the server. Commands run as written, but those that
// change the connection's state, block, or administer the server are
// refused; the rest read or write as the server's command table says.

func checkRedis(c *store.Connection) error {
	if err := checkSSL(c); err != nil {
		return err
	}

	if strings.ContainsAny(c.Host, "/,@") {
		return errors.New("the host takes one host name; clusters are reached through a single endpoint")
	}

	if _, err := redisDB(c); err != nil {
		return err
	}

	return nil
}

func redisDB(c *store.Connection) (int, error) {
	if strings.TrimSpace(c.Database) == "" {
		return 0, nil
	}

	n, err := strconv.Atoi(strings.TrimSpace(c.Database))
	if err != nil || n < 0 {
		return 0, errors.New("the database is a number, such as 0")
	}

	return n, nil
}

var redisClients = newClients(func(c *redis.Client) { _ = c.Close() })

type redisStore struct {
	conn     *store.Connection
	password string
	db       int
}

func openRedis(c *store.Connection, password string) (KeyValueStore, error) {
	db, err := redisDB(c)
	if err != nil {
		return nil, err
	}

	if _, err := engine.Dialer(c); err != nil {
		return nil, err
	}

	return &redisStore{conn: c, password: password, db: db}, nil
}

// client is the client of database db, and a release for when the call
// is done; each database has its own pool, as a Redis connection is bound
// to one.
func (r *redisStore) client(db int) (*redis.Client, func(), error) {
	c := r.conn
	key := clientKey(c.ID, c.DBType, c.Host, strconv.Itoa(c.Port), c.Username, r.password, c.Options["ssl"], c.ProxyURL,
		strconv.Itoa(db), strconv.Itoa(c.Limits.MaxOpen))

	return redisClients.get(key, func() (*redis.Client, error) {
		port := c.Port
		if port == 0 {
			port = 6379
		}

		opts := &redis.Options{
			Addr:     net.JoinHostPort(strings.TrimSpace(c.Host), strconv.Itoa(port)),
			Username: c.Username,
			Password: r.password,
			DB:       db,
			// RESP2 answers in plain arrays, which every server speaks and
			// JSON can hold.
			Protocol:        2,
			DisableIdentity: true,
			DialTimeout:     10 * time.Second,
			ReadTimeout:     30 * time.Second,
			WriteTimeout:    30 * time.Second,
			PoolSize:        10,
			ClientName:      "dataport",
			// The connection's timeout reaches the server through the
			// context.
			ContextTimeoutEnabled: true,
		}

		if c.Limits.MaxOpen > 0 {
			opts.PoolSize = c.Limits.MaxOpen
		}

		switch c.Options["ssl"] {
		case "true":
			opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, ServerName: strings.TrimSpace(c.Host)}
		case "skip-verify":
			opts.TLSConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // admin opt-in
		}

		dial, err := engine.Dialer(c)
		if err != nil {
			return nil, err
		}

		// A dialer of our own replaces the driver's, which is the one that
		// starts TLS; through a proxy TLS starts here.
		if dial != nil {
			tlsConfig := opts.TLSConfig
			opts.Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := dial(ctx, network, addr)
				if err != nil || tlsConfig == nil {
					return conn, err
				}

				tc := tls.Client(conn, tlsConfig)
				if err := tc.HandshakeContext(ctx); err != nil {
					_ = conn.Close()

					return nil, err
				}

				return tc, nil
			}
		}

		return redis.NewClient(opts), nil
	})
}

// fail turns a driver error into what the server shows: an error reply
// keeps its message, which names no host; failing to reach the server is
// a ConnError.
func (r *redisStore) fail(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, redis.Nil) {
		return nil
	}

	// Already the user's to fix, such as a key that exists.
	if errors.Is(err, ErrBadRequest) {
		return err
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	msg := err.Error()
	auth := strings.HasPrefix(msg, "WRONGPASS") || strings.HasPrefix(msg, "NOAUTH") || strings.Contains(msg, "invalid username-password")

	// A cluster's redirect names a node's address: the host is for
	// administrators to see.
	redirect := strings.HasPrefix(msg, "MOVED ") || strings.HasPrefix(msg, "ASK ") || strings.HasPrefix(msg, "CLUSTERDOWN")

	var re redis.Error
	if errors.As(err, &re) && !auth && !redirect {
		return refused("%s", msg)
	}

	if redirect {
		err = fmt.Errorf("%w; the host is one node of a cluster: give the cluster's single endpoint instead", err)
	}

	return &engine.ConnError{Err: fmt.Errorf("%s; %w", r.conn.DBType, err), Auth: auth, UserCredentials: r.conn.UserCredentials}
}

func (r *redisStore) Ping(ctx context.Context) error {
	c, done, err := r.client(r.db)
	if err != nil {
		return err
	}
	defer done()

	return r.fail(ctx, c.Ping(ctx).Err())
}

// Databases lists the databases holding keys, with the connection's own
// first even when empty.
func (r *redisStore) Databases(ctx context.Context) ([]KVDatabase, error) {
	c, done, err := r.client(r.db)
	if err != nil {
		return nil, err
	}
	defer done()

	info, err := c.Info(ctx, "keyspace").Result()
	if err != nil {
		return nil, r.fail(ctx, err)
	}

	out := []KVDatabase{}
	seen := false

	for line := range strings.Lines(info) {
		// db0:keys=12,expires=0,avg_ttl=0
		name, rest, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok || !strings.HasPrefix(name, "db") {
			continue
		}

		n, err := strconv.Atoi(name[2:])
		if err != nil {
			continue
		}

		d := KVDatabase{Index: n}

		for f := range strings.SplitSeq(rest, ",") {
			if v, ok := strings.CutPrefix(f, "keys="); ok {
				d.Keys, _ = strconv.ParseInt(v, 10, 64)
			}
		}

		seen = seen || n == r.db
		out = append(out, d)
	}

	if !seen {
		out = append(out, KVDatabase{Index: r.db})
	}

	slices.SortFunc(out, func(a, b KVDatabase) int { return a.Index - b.Index })

	return out, nil
}

// maxScanRounds bounds the SCAN calls of one page, as a pattern matching
// few keys may take many rounds to fill it.
const maxScanRounds = 50

func (r *redisStore) Scan(ctx context.Context, db int, req ScanKeys) (*ScanKeysResult, error) {
	c, done, err := r.client(db)
	if err != nil {
		return nil, err
	}
	defer done()

	var cursor uint64
	if req.Cursor != "" {
		if cursor, err = strconv.ParseUint(req.Cursor, 10, 64); err != nil {
			return nil, fmt.Errorf("%w: bad cursor", ErrBadRequest)
		}
	}

	pattern := req.Pattern
	if pattern == "" {
		pattern = "*"
	}

	var keys []string

	for range maxScanRounds {
		var page []string

		page, cursor, err = c.ScanType(ctx, cursor, pattern, int64(max(req.Limit, 100)), req.Type).Result()
		if err != nil {
			return nil, r.fail(ctx, err)
		}

		keys = append(keys, page...)
		if cursor == 0 || len(keys) >= req.Limit {
			break
		}
	}

	res := &ScanKeysResult{Keys: make([]KeyInfo, len(keys))}
	if cursor != 0 {
		res.Next = strconv.FormatUint(cursor, 10)
	}

	if len(keys) == 0 {
		return res, nil
	}

	pipe := c.Pipeline()
	types := make([]*redis.StatusCmd, len(keys))
	ttls := make([]*redis.DurationCmd, len(keys))

	for i, k := range keys {
		types[i] = pipe.Type(ctx, k)
		ttls[i] = pipe.PTTL(ctx, k)
	}

	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return nil, r.fail(ctx, err)
	}

	res.Keys = res.Keys[:0]

	// A key that expired since the scan reads as type none.
	for i, k := range keys {
		if t := types[i].Val(); t != "none" {
			res.Keys = append(res.Keys, KeyInfo{Key: keyText(k), Type: t, TTL: ttlMillis(ttls[i].Val())})
		}
	}

	slices.SortFunc(res.Keys, func(a, b KeyInfo) int { return strings.Compare(a.Key, b.Key) })

	return res, nil
}

// A key that is not UTF-8 travels as "base64:…", which JSON can hold;
// keyName reads it back. A key whose name starts with "base64:" is encoded
// too, so every "base64:" name is one to decode and no two keys look alike.
func keyText(k string) string {
	if utf8.ValidString(k) && !strings.HasPrefix(k, "base64:") {
		return k
	}

	return "base64:" + base64.StdEncoding.EncodeToString([]byte(k))
}

func keyName(k string) string {
	if rest, ok := strings.CutPrefix(k, "base64:"); ok {
		if b, err := base64.StdEncoding.DecodeString(rest); err == nil {
			return string(b)
		}
	}

	return k
}

// ttlMillis is a PTTL answer in milliseconds, -1 for none.
func ttlMillis(d time.Duration) int64 {
	if d < 0 {
		return -1
	}

	return d.Milliseconds()
}

func (r *redisStore) Get(ctx context.Context, db int, key string) (*KVValue, error) {
	key = keyName(key)

	c, done, err := r.client(db)
	if err != nil {
		return nil, err
	}
	defer done()

	typ, err := c.Type(ctx, key).Result()
	if err != nil {
		return nil, r.fail(ctx, err)
	}

	if typ == "none" {
		return nil, refused("key %q does not exist", key)
	}

	ttl, err := c.PTTL(ctx, key).Result()
	if err != nil {
		return nil, r.fail(ctx, err)
	}

	v := &KVValue{Key: key, Type: typ, TTL: ttlMillis(ttl)}

	switch typ {
	case "string":
		err = r.getString(ctx, c, v)
	case "hash":
		err = r.getHash(ctx, c, v)
	case "list":
		v.Length, err = c.LLen(ctx, key).Result()
		if err == nil {
			v.Value, err = c.LRange(ctx, key, 0, MaxElements-1).Result()
		}
	case "set":
		err = r.getSet(ctx, c, v)
	case "zset":
		err = r.getZSet(ctx, c, v)
	case "stream":
		err = r.getStream(ctx, c, v)
	default:
		// Module types (JSON, time series…) are read with their commands.
		v.Value = nil
	}

	if err != nil {
		return nil, r.fail(ctx, err)
	}

	v.Truncated = v.Truncated || (typ != "string" && v.Length > MaxElements)

	// A hash, list, set or sorted set with a member that is not UTF-8 shows
	// it in base64, and is not offered for editing.
	if typ != "string" {
		v.Value, v.Binary = binarySafe(v.Value)
	}

	// The readers above went by the real name; it goes out as JSON can
	// hold it.
	v.Key = keyText(key)

	return v, nil
}

// binarySafe writes the strings of a value that are not UTF-8 in base64
// with a "base64:" prefix, and tells whether there were any.
func binarySafe(v any) (any, bool) {
	enc := func(s string) (string, bool) {
		if t, ok := text(s); ok {
			return t, false
		}

		return "base64:" + base64.StdEncoding.EncodeToString([]byte(s)), true
	}

	found := false

	switch t := v.(type) {
	case map[string]string:
		out := make(map[string]string, len(t))

		for k, e := range t {
			k2, b1 := enc(k)
			e2, b2 := enc(e)
			out[k2] = e2
			found = found || b1 || b2
		}

		return out, found
	case []string:
		for i, e := range t {
			var b bool
			t[i], b = enc(e)
			found = found || b
		}

		return t, found
	case []ZMember:
		for i := range t {
			var b bool
			t[i].Member, b = enc(t[i].Member)
			found = found || b
		}

		return t, found
	case []StreamEntry:
		for _, e := range t {
			fields := make(map[string]any, len(e.Fields))

			for k, f := range e.Fields {
				k2, b := enc(k)
				found = found || b

				if s, ok := f.(string); ok {
					f, b = enc(s)
					found = found || b
				}

				fields[k2] = f
			}

			for k := range e.Fields {
				delete(e.Fields, k)
			}

			for k, f := range fields {
				e.Fields[k] = f
			}
		}

		return t, found
	}

	return v, false
}

func (r *redisStore) getString(ctx context.Context, c *redis.Client, v *KVValue) error {
	n, err := c.StrLen(ctx, v.Key).Result()
	if err != nil {
		return err
	}

	s, err := c.GetRange(ctx, v.Key, 0, MaxStringBytes-1).Result()
	if err != nil {
		return err
	}

	v.Length, v.Truncated = n, n > MaxStringBytes

	if t, ok := text(s); ok {
		v.Value = t
	} else {
		v.Value, v.Binary = base64.StdEncoding.EncodeToString([]byte(s)), true
	}

	return nil
}

func (r *redisStore) getHash(ctx context.Context, c *redis.Client, v *KVValue) error {
	n, err := c.HLen(ctx, v.Key).Result()
	if err != nil {
		return err
	}

	v.Length = n
	m := map[string]string{}

	var cursor uint64

	for {
		var page []string

		page, cursor, err = c.HScan(ctx, v.Key, cursor, "*", 500).Result()
		if err != nil {
			return err
		}

		for i := 0; i+1 < len(page) && len(m) < MaxElements; i += 2 {
			m[page[i]] = page[i+1]
		}

		if cursor == 0 || len(m) >= MaxElements {
			break
		}
	}

	v.Value = m

	return nil
}

func (r *redisStore) getSet(ctx context.Context, c *redis.Client, v *KVValue) error {
	n, err := c.SCard(ctx, v.Key).Result()
	if err != nil {
		return err
	}

	v.Length = n
	members := []string{}

	var cursor uint64

	for {
		var page []string

		page, cursor, err = c.SScan(ctx, v.Key, cursor, "*", 500).Result()
		if err != nil {
			return err
		}

		members = append(members, page...)
		if cursor == 0 || len(members) >= MaxElements {
			break
		}
	}

	if len(members) > MaxElements {
		members = members[:MaxElements]
	}

	slices.Sort(members)
	v.Value = members

	return nil
}

func (r *redisStore) getZSet(ctx context.Context, c *redis.Client, v *KVValue) error {
	n, err := c.ZCard(ctx, v.Key).Result()
	if err != nil {
		return err
	}

	zs, err := c.ZRangeWithScores(ctx, v.Key, 0, MaxElements-1).Result()
	if err != nil {
		return err
	}

	members := make([]ZMember, len(zs))
	for i, z := range zs {
		members[i] = ZMember{Member: fmt.Sprint(z.Member), Score: Score(z.Score)}
	}

	v.Length, v.Value = n, members

	return nil
}

func (r *redisStore) getStream(ctx context.Context, c *redis.Client, v *KVValue) error {
	n, err := c.XLen(ctx, v.Key).Result()
	if err != nil {
		return err
	}

	// The latest entries first.
	msgs, err := c.XRevRangeN(ctx, v.Key, "+", "-", MaxElements).Result()
	if err != nil {
		return err
	}

	entries := make([]StreamEntry, len(msgs))
	for i, m := range msgs {
		entries[i] = StreamEntry{ID: m.ID, Fields: m.Values}
	}

	v.Length, v.Value = n, entries

	return nil
}

func (r *redisStore) Set(ctx context.Context, db int, w KVWrite) error {
	c, done, err := r.client(db)
	if err != nil {
		return err
	}
	defer done()

	w.Key = keyName(w.Key)

	// The checks and the write run under WATCH, so a key created or
	// expired meanwhile fails the transaction instead of being overwritten.
	err = c.Watch(ctx, func(tx *redis.Tx) error {
		return r.setIn(ctx, tx, w)
	}, w.Key)
	if errors.Is(err, redis.TxFailedErr) {
		return refused("key %q changed while it was written; try again", w.Key)
	}

	return r.fail(ctx, err)
}

// setIn writes w within the WATCH of Set.
func (r *redisStore) setIn(ctx context.Context, tx *redis.Tx, w KVWrite) error {
	if w.New {
		n, err := tx.Exists(ctx, w.Key).Result()
		if err != nil {
			return err
		}

		if n > 0 {
			return refused("key %q exists already; open it to change it", w.Key)
		}
	}

	ttl := time.Duration(-1)

	if w.TTL == nil {
		old, err := tx.PTTL(ctx, w.Key).Result()
		if err != nil {
			return err
		}

		if old > 0 {
			ttl = old
		}
	} else if *w.TTL > 0 {
		ttl = time.Duration(*w.TTL) * time.Second
	}

	// The old value goes and the new one comes in one transaction.
	_, err := tx.TxPipelined(ctx, func(p redis.Pipeliner) error {
		p.Del(ctx, w.Key)

		switch w.Type {
		case "string":
			var s string
			_ = json.Unmarshal(w.Value, &s)
			p.Set(ctx, w.Key, s, 0)
		case "hash":
			var m map[string]string
			_ = json.Unmarshal(w.Value, &m)
			p.HSet(ctx, w.Key, m)
		case "list":
			var l []string
			_ = json.Unmarshal(w.Value, &l)
			p.RPush(ctx, w.Key, toAny(l)...)
		case "set":
			var l []string
			_ = json.Unmarshal(w.Value, &l)
			p.SAdd(ctx, w.Key, toAny(l)...)
		case "zset":
			var z []ZMember
			_ = json.Unmarshal(w.Value, &z)

			zs := make([]redis.Z, len(z))
			for i, m := range z {
				zs[i] = redis.Z{Member: m.Member, Score: float64(m.Score)}
			}

			p.ZAdd(ctx, w.Key, zs...)
		}

		if ttl > 0 {
			p.PExpire(ctx, w.Key, ttl)
		}

		return nil
	})

	return err
}

func toAny(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}

	return out
}

func (r *redisStore) Expire(ctx context.Context, db int, key string, seconds int64) (bool, error) {
	key = keyName(key)

	c, done, err := r.client(db)
	if err != nil {
		return false, err
	}
	defer done()

	var ok bool
	if seconds > 0 {
		ok, err = c.Expire(ctx, key, time.Duration(seconds)*time.Second).Result()
	} else {
		ok, err = c.Persist(ctx, key).Result()
	}

	return ok, r.fail(ctx, err)
}

func (r *redisStore) Delete(ctx context.Context, db int, keys []string) (int64, error) {
	names := make([]string, len(keys))
	for i, k := range keys {
		names[i] = keyName(k)
	}

	keys = names

	c, done, err := r.client(db)
	if err != nil {
		return 0, err
	}
	defer done()

	n, err := c.Unlink(ctx, keys...).Result()

	return n, r.fail(ctx, err)
}

// Commands run from an allowlist of the commands that read or change the
// keys of one database, decided here rather than by the server's command
// table, which Redis 6 fills differently and an ACL may hide. Everything
// else is refused: commands that change the connection's state (SELECT,
// MULTI, CLIENT), block (BLPOP, XREAD BLOCK), subscribe, reach another
// database or server (MOVE, COPY … DB, MIGRATE), administer the server, or
// run scripts, which may do any of these whatever the grant (a script run
// with EVAL_RO can still SELECT another database or loop forever).

// readCommands only read keys of the selected database.
var readCommands = setOf(
	"bitcount", "bitfield_ro", "bitpos", "dbsize", "dump", "exists", "expiretime", "geodist", "geohash", "geopos",
	"georadius_ro", "georadiusbymember_ro", "geosearch", "get", "getbit", "getrange", "hexists", "hexpiretime", "hget",
	"hgetall", "hkeys", "hlen", "hmget", "hpexpiretime", "hpttl", "hrandfield", "hscan", "hstrlen", "httl", "hvals",
	"keys", "lcs", "lindex", "llen", "lpos", "lrange", "mget", "pexpiretime", "pttl", "randomkey", "scan",
	"scard", "sdiff", "sinter", "sintercard", "sismember", "smembers", "smismember", "sort_ro", "srandmember", "sscan",
	"strlen", "substr", "sunion", "touch", "ttl", "type", "xlen", "xpending", "xrange", "xrevrange", "zcard", "zcount",
	"zdiff", "zinter", "zintercard", "zlexcount", "zmscore", "zrandmember", "zrange", "zrangebylex", "zrangebyscore",
	"zrank", "zrevrange", "zrevrangebylex", "zrevrangebyscore", "zrevrank", "zscan", "zscore", "zunion",
	// About the server, without naming hosts (ROLE and INFO name replicas).
	"ping", "echo", "time", "lastsave",
	// JSON (RedisJSON, Redis 8 and Valkey's module).
	"json.get", "json.mget", "json.type", "json.strlen", "json.arrlen", "json.arrindex", "json.objkeys", "json.objlen",
	"json.resp",
)

// writeCommands change keys of the selected database only. PFCOUNT is one:
// it rewrites the cache in the value it reads. RESTORE is left out: a
// crafted payload can crash a server that does not check it.
var writeCommands = setOf(
	"append", "bitfield", "bitop", "copy", "decr", "decrby", "del", "expire", "expireat", "flushdb", "geoadd", "georadius",
	"georadiusbymember", "geosearchstore", "getdel", "getex", "getset", "hdel", "hexpire", "hexpireat", "hgetdel", "hgetex",
	"hincrby", "hincrbyfloat", "hmset", "hpersist", "hpexpire", "hpexpireat", "hset", "hsetex", "hsetnx", "incr", "incrby",
	"incrbyfloat", "linsert", "lmove", "lmpop", "lpop", "lpush", "lpushx", "lrem", "lset", "ltrim", "mset", "msetnx",
	"persist", "pexpire", "pexpireat", "pfadd", "pfcount", "pfmerge", "psetex", "rename", "renamenx", "rpop",
	"rpoplpush", "rpush", "rpushx", "sadd", "sdiffstore", "set", "setbit", "setex", "setnx", "setrange", "sinterstore",
	"smove", "sort", "spop", "srem", "sunionstore", "unlink", "xack", "xadd", "xautoclaim", "xclaim", "xdel", "xsetid",
	"xtrim", "zadd", "zdiffstore", "zincrby", "zinterstore", "zmpop", "zpopmax", "zpopmin", "zrangestore", "zrem",
	"zremrangebylex", "zremrangebyrank", "zremrangebyscore", "zunionstore",
	"json.set", "json.mset", "json.merge", "json.del", "json.forget", "json.clear", "json.toggle", "json.numincrby",
	"json.nummultby", "json.strappend", "json.arrappend", "json.arrinsert", "json.arrpop", "json.arrtrim",
)

// subcommands of container commands, by parent: true reads, false writes.
// Others of these parents are refused.
var subcommands = map[string]map[string]bool{
	"object": {"encoding": true, "freq": true, "idletime": true, "refcount": true},
	"memory": {"usage": true},
	"xinfo":  {"stream": true, "groups": true, "consumers": true},
	"xgroup": {"create": false, "createconsumer": false, "delconsumer": false, "destroy": false, "setid": false},
}

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}

	return m
}

func (r *redisStore) Classify(_ context.Context, args []string) (CommandClass, error) {
	name := strings.ToLower(args[0])
	refuse := func(what string) (CommandClass, error) {
		return 0, fmt.Errorf("%w: %s cannot run here", ErrBadRequest, strings.ToUpper(what))
	}

	if subs, ok := subcommands[name]; ok {
		if len(args) < 2 {
			return 0, fmt.Errorf("%w: %s needs a subcommand", ErrBadRequest, strings.ToUpper(name))
		}

		read, known := subs[strings.ToLower(args[1])]
		if !known {
			return refuse(name + " " + args[1])
		}

		if read {
			return CommandRead, nil
		}

		return CommandWrite, nil
	}

	switch {
	case readCommands[name]:
		return CommandRead, nil
	case !writeCommands[name]:
		return refuse(name)
	}

	// COPY into another database reaches past this one.
	if name == "copy" && len(args) > 3 && slices.ContainsFunc(args[3:], func(a string) bool { return strings.EqualFold(a, "db") }) {
		return refuse("copy … db")
	}

	return CommandWrite, nil
}

func (r *redisStore) Do(ctx context.Context, db int, args []string) (any, error) {
	c, done, err := r.client(db)
	if err != nil {
		return nil, err
	}
	defer done()

	v, err := c.Do(ctx, toAny(args)...).Result()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}

	if err != nil {
		return nil, r.fail(ctx, err)
	}

	return plainReply(v), nil
}

// plainReply is a reply JSON can hold: maps get string keys, and a string
// that is not UTF-8 is written as base64 with a "base64:" prefix, which
// JSON would otherwise fill with replacement characters.
func plainReply(v any) any {
	switch t := v.(type) {
	case string:
		if s, ok := text(t); ok {
			return s
		}

		return "base64:" + base64.StdEncoding.EncodeToString([]byte(t))
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i] = plainReply(e)
		}

		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, e := range t {
			out[fmt.Sprint(k)] = plainReply(e)
		}

		return out
	case map[string]any:
		for k, e := range t {
			t[k] = plainReply(e)
		}

		return t
	case error:
		return t.Error()
	}

	return v
}

// ExportKeys scans every key a pattern and type match and hands each over
// with its whole value, up to MaxExportElements elements or
// MaxExportStringBytes of a string. A key that expires during the export
// is left out.
func (r *redisStore) ExportKeys(ctx context.Context, req ExportKeys, fn func(v *KVValue) error) error {
	c, done, err := r.client(req.DB)
	if err != nil {
		return err
	}
	defer done()

	pattern := req.Pattern
	if pattern == "" {
		pattern = "*"
	}

	// SCAN may return a key twice; a set of hashes keeps it from being
	// written twice, at a few bytes a key however long the keys are.
	seed := maphash.MakeSeed()
	seen := map[uint64]struct{}{}

	var cursor uint64

	for {
		var page []string

		page, cursor, err = c.ScanType(ctx, cursor, pattern, 500, req.Type).Result()
		if err != nil {
			return r.fail(ctx, err)
		}

		slices.Sort(page)

		for _, key := range page {
			h := maphash.String(seed, key)
			if _, dup := seen[h]; dup {
				continue
			}

			seen[h] = struct{}{}

			v, err := r.exportValue(ctx, c, key)
			if err != nil {
				return r.fail(ctx, err)
			}

			if v == nil {
				continue
			}

			if err := fn(v); err != nil {
				return err
			}
		}

		if cursor == 0 {
			return nil
		}
	}
}

// exportValue reads a whole value; nil when the key is gone.
func (r *redisStore) exportValue(ctx context.Context, c *redis.Client, key string) (*KVValue, error) {
	typ, err := c.Type(ctx, key).Result()
	if err != nil || typ == "none" {
		return nil, err
	}

	ttl, err := c.PTTL(ctx, key).Result()
	if err != nil {
		return nil, err
	}

	v := &KVValue{Key: key, Type: typ, TTL: ttlMillis(ttl)}

	const last = MaxExportElements - 1

	switch typ {
	case "string":
		if v.Length, err = c.StrLen(ctx, key).Result(); err != nil {
			return nil, err
		}

		s, err := c.GetRange(ctx, key, 0, MaxExportStringBytes-1).Result()
		if err != nil {
			return nil, err
		}

		v.Truncated = v.Length > MaxExportStringBytes

		if t, ok := text(s); ok {
			v.Value = t
		} else {
			v.Value, v.Binary = base64.StdEncoding.EncodeToString([]byte(s)), true
		}
	case "hash":
		if v.Length, err = c.HLen(ctx, key).Result(); err != nil {
			return nil, err
		}

		m := map[string]string{}

		var cursor uint64

		for {
			var page []string

			if page, cursor, err = c.HScan(ctx, key, cursor, "*", 1000).Result(); err != nil {
				return nil, err
			}

			for i := 0; i+1 < len(page) && len(m) < MaxExportElements; i += 2 {
				m[page[i]] = page[i+1]
			}

			if cursor == 0 || len(m) >= MaxExportElements {
				break
			}
		}

		v.Value = m
	case "list":
		if v.Length, err = c.LLen(ctx, key).Result(); err != nil {
			return nil, err
		}

		if v.Value, err = c.LRange(ctx, key, 0, last).Result(); err != nil {
			return nil, err
		}
	case "set":
		if v.Length, err = c.SCard(ctx, key).Result(); err != nil {
			return nil, err
		}

		members := []string{}

		var cursor uint64

		for {
			var page []string

			if page, cursor, err = c.SScan(ctx, key, cursor, "*", 1000).Result(); err != nil {
				return nil, err
			}

			members = append(members, page...)
			if cursor == 0 || len(members) >= MaxExportElements {
				break
			}
		}

		if len(members) > MaxExportElements {
			members = members[:MaxExportElements]
		}

		slices.Sort(members)
		v.Value = members
	case "zset":
		if v.Length, err = c.ZCard(ctx, key).Result(); err != nil {
			return nil, err
		}

		zs, err := c.ZRangeWithScores(ctx, key, 0, last).Result()
		if err != nil {
			return nil, err
		}

		members := make([]ZMember, len(zs))
		for i, z := range zs {
			members[i] = ZMember{Member: fmt.Sprint(z.Member), Score: Score(z.Score)}
		}

		v.Value = members
	case "stream":
		if v.Length, err = c.XLen(ctx, key).Result(); err != nil {
			return nil, err
		}

		// Oldest first, as a file is read.
		msgs, err := c.XRangeN(ctx, key, "-", "+", MaxExportElements).Result()
		if err != nil {
			return nil, err
		}

		entries := make([]StreamEntry, len(msgs))
		for i, m := range msgs {
			entries[i] = StreamEntry{ID: m.ID, Fields: m.Values}
		}

		v.Value = entries
	}

	if typ != "string" {
		v.Truncated = v.Length > MaxExportElements
		v.Value, v.Binary = binarySafe(v.Value)
	}

	v.Key = keyText(key)

	return v, nil
}
