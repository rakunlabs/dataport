package datastore

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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

var redisClients = newClients(func(c *redis.Client) {
	redisCommands.Delete(c)

	_ = c.Close()
})

type redisStore struct {
	conn     *store.Connection
	password string
	db       int
}

// redisCommands are the servers' command tables by client, read once.
var redisCommands sync.Map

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

	if ctx.Err() != nil {
		return ctx.Err()
	}

	msg := err.Error()
	auth := strings.HasPrefix(msg, "WRONGPASS") || strings.HasPrefix(msg, "NOAUTH") || strings.Contains(msg, "invalid username-password")

	var re redis.Error
	if errors.As(err, &re) && !auth {
		return refused("%s", msg)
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
			res.Keys = append(res.Keys, KeyInfo{Key: k, Type: t, TTL: ttlMillis(ttls[i].Val())})
		}
	}

	slices.SortFunc(res.Keys, func(a, b KeyInfo) int { return strings.Compare(a.Key, b.Key) })

	return res, nil
}

// ttlMillis is a PTTL answer in milliseconds, -1 for none.
func ttlMillis(d time.Duration) int64 {
	if d < 0 {
		return -1
	}

	return d.Milliseconds()
}

func (r *redisStore) Get(ctx context.Context, db int, key string) (*KVValue, error) {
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
			for k, f := range e.Fields {
				if s, ok := f.(string); ok {
					var b bool
					e.Fields[k], b = enc(s)
					found = found || b
				}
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
		members[i] = ZMember{Member: fmt.Sprint(z.Member), Score: z.Score}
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

	if w.New {
		n, err := c.Exists(ctx, w.Key).Result()
		if err != nil {
			return r.fail(ctx, err)
		}

		if n > 0 {
			return refused("key %q exists already; open it to change it", w.Key)
		}
	}

	ttl := time.Duration(-1)

	if w.TTL == nil {
		old, err := c.PTTL(ctx, w.Key).Result()
		if err != nil {
			return r.fail(ctx, err)
		}

		if old > 0 {
			ttl = old
		}
	} else if *w.TTL > 0 {
		ttl = time.Duration(*w.TTL) * time.Second
	}

	// The old value goes and the new one comes in one transaction.
	_, err = c.TxPipelined(ctx, func(p redis.Pipeliner) error {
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
				zs[i] = redis.Z{Member: m.Member, Score: m.Score}
			}

			p.ZAdd(ctx, w.Key, zs...)
		}

		if ttl > 0 {
			p.PExpire(ctx, w.Key, ttl)
		}

		return nil
	})

	return r.fail(ctx, err)
}

func toAny(l []string) []any {
	out := make([]any, len(l))
	for i, s := range l {
		out[i] = s
	}

	return out
}

func (r *redisStore) Expire(ctx context.Context, db int, key string, seconds int64) (bool, error) {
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
	c, done, err := r.client(db)
	if err != nil {
		return 0, err
	}
	defer done()

	n, err := c.Unlink(ctx, keys...).Result()

	return n, r.fail(ctx, err)
}

// refusedCommands change the connection's state, which a pool shares,
// reach past one database, or administer the server.
var refusedCommands = map[string]bool{
	"select": true, "auth": true, "hello": true, "client": true, "reset": true, "quit": true,
	"multi": true, "exec": true, "discard": true, "watch": true, "unwatch": true,
	"monitor": true, "sync": true, "psync": true, "wait": true, "waitaof": true,
	"flushall": true, "swapdb": true, "shutdown": true, "debug": true,
	// Container commands that administer the server, whatever the
	// subcommand.
	"config": true, "acl": true, "module": true, "cluster": true, "latency": true, "slowlog": true,
	"replicaof": true, "slaveof": true, "failover": true, "save": true, "bgsave": true, "bgrewriteaof": true, "pubsub": true,
}

// refusedFlags mark commands that administer the server, block, or
// subscribe.
var refusedFlags = []string{"admin", "pubsub", "blocking"}

func (r *redisStore) Classify(ctx context.Context, args []string) (CommandClass, error) {
	name := strings.ToLower(args[0])
	if refusedCommands[name] {
		return 0, fmt.Errorf("%w: %s cannot run here", ErrBadRequest, strings.ToUpper(name))
	}

	commands, err := r.commandTable(ctx)
	if err != nil {
		return 0, err
	}

	info, ok := commands[name]

	// A container command (OBJECT, XGROUP, FUNCTION…) carries its flags on
	// its subcommands, listed as parent|child.
	if ok && len(args) > 1 {
		if sub, found := commands[name+"|"+strings.ToLower(args[1])]; found {
			info = sub
		}
	}

	if ok && len(info.Flags) == 0 && hasSubcommands(commands, name) {
		// A subcommand the table does not list, or none given.
		return 0, fmt.Errorf("%w: %s needs a known subcommand", ErrBadRequest, strings.ToUpper(name))
	}

	if !ok {
		// A command the table does not list, or a server that hides the
		// table, may write.
		if commands != nil {
			return 0, fmt.Errorf("%w: unknown command %s", ErrBadRequest, strings.ToUpper(name))
		}

		return CommandWrite, nil
	}

	for _, f := range refusedFlags {
		if slices.Contains(info.Flags, f) {
			return 0, fmt.Errorf("%w: %s cannot run here", ErrBadRequest, strings.ToUpper(name))
		}
	}

	if info.ReadOnly || slices.Contains(info.Flags, "readonly") {
		return CommandRead, nil
	}

	// A subcommand without flags reports on the server (MEMORY STATS,
	// SCRIPT EXISTS) or manages it; those that only read are let through.
	if strings.Contains(info.Name, "|") && !slices.Contains(info.Flags, "write") {
		if serverReads[info.Name] {
			return CommandRead, nil
		}

		return 0, fmt.Errorf("%w: %s cannot run here", ErrBadRequest, strings.ToUpper(strings.ReplaceAll(info.Name, "|", " ")))
	}

	// Scripts and functions may write whatever they hold.
	return CommandWrite, nil
}

// serverReads are subcommands without flags that only read.
var serverReads = map[string]bool{
	"memory|usage": true, "memory|stats": true, "memory|doctor": true, "script|exists": true,
	"function|list": true, "function|dump": true, "function|stats": true, "command|info": true,
	"command|count": true, "command|docs": true, "command|list": true, "command|getkeys": true,
}

// hasSubcommands tells a container command from a plain one.
func hasSubcommands(commands map[string]*redis.CommandInfo, name string) bool {
	for k := range commands {
		if strings.HasPrefix(k, name+"|") {
			return true
		}
	}

	return false
}

// commandTable is the server's command table; nil where the server hides
// it.
func (r *redisStore) commandTable(ctx context.Context) (map[string]*redis.CommandInfo, error) {
	c, done, err := r.client(r.db)
	if err != nil {
		return nil, err
	}
	defer done()

	if t, ok := redisCommands.Load(c); ok {
		if cmds, ok := t.(map[string]*redis.CommandInfo); ok {
			return cmds, nil
		}
	}

	cmds, err := c.Command(ctx).Result()
	if err != nil {
		var re redis.Error
		if !errors.As(err, &re) {
			return nil, r.fail(ctx, err)
		}

		cmds = nil
	}

	redisCommands.Store(c, cmds)

	return cmds, nil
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
