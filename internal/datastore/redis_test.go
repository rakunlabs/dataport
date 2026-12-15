package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestParseCommand(t *testing.T) {
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"GET a", []string{"GET", "a"}},
		{`  SET  "a key"  'it''s' `, []string{"SET", "a key", "its"}},
		{`SET k "line\nbreak \"q\""`, []string{"SET", "k", "line\nbreak \"q\""}},
		{`HSET h f ""`, []string{"HSET", "h", "f", ""}},
	} {
		got, err := ParseCommand(tc.line)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q %v, want %q", tc.line, got, err, tc.want)
		}
	}

	for _, bad := range []string{"", "   ", `GET "a`, `GET 'a`} {
		if _, err := ParseCommand(bad); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%q: want a bad request, got %v", bad, err)
		}
	}
}

func TestKeyValueChecks(t *testing.T) {
	for _, w := range []KVWrite{
		{Key: "k", Type: "string", Value: json.RawMessage(`"v"`)},
		{Key: "k", Type: "hash", Value: json.RawMessage(`{"f":"v"}`)},
		{Key: "k", Type: "list", Value: json.RawMessage(`["a","b"]`)},
		{Key: "k", Type: "zset", Value: json.RawMessage(`[{"member":"a","score":1}]`)},
	} {
		if err := CheckWrite(&w); err != nil {
			t.Errorf("%s: %v", w.Type, err)
		}
	}

	for _, w := range []KVWrite{
		{Key: "", Type: "string", Value: json.RawMessage(`"v"`)},
		{Key: "k", Type: "string", Value: json.RawMessage(`1`)},
		{Key: "k", Type: "hash", Value: json.RawMessage(`{"f":1}`)},
		{Key: "k", Type: "set", Value: json.RawMessage(`[]`)},
		{Key: "k", Type: "stream", Value: json.RawMessage(`[]`)},
	} {
		if err := CheckWrite(&w); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%s %s: want a bad request, got %v", w.Type, w.Value, err)
		}
	}

	if err := CheckScan(&ScanKeys{Type: "bogus"}); !errors.Is(err, ErrBadRequest) {
		t.Errorf("bad type: %v", err)
	}

	if engine.KindOf("redis") != engine.KindKeyValue || engine.KindOf("valkey") != engine.KindKeyValue || !engine.SupportsProxy("redis") {
		t.Error("redis and valkey should be key-value types that take a proxy")
	}

	if err := checkRedis(&store.Connection{Host: "a,b", Options: map[string]string{}}); err == nil {
		t.Error("a host list should be refused")
	}

	if err := checkRedis(&store.Connection{Host: "a", Database: "x", Options: map[string]string{}}); err == nil {
		t.Error("a database that is not a number should be refused")
	}
}

// TestRedisLive runs against DATAPORT_TEST_REDIS (host:port) with an
// account in DATAPORT_TEST_REDIS_USER and _PASSWORD, or none.
func TestRedisLive(t *testing.T) {
	c := liveConn(t, "DATAPORT_TEST_REDIS", "redis")
	c.ID = "live"

	k, err := OpenKeyValue(c, os.Getenv("DATAPORT_TEST_REDIS_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	const db = 3

	if err := k.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := k.Do(ctx, db, []string{"FLUSHDB"}); err != nil {
		t.Fatal(err)
	}

	ttl := int64(100)
	for _, w := range []KVWrite{
		{Key: "s", Type: "string", Value: json.RawMessage(`"hello"`), TTL: &ttl},
		{Key: "h", Type: "hash", Value: json.RawMessage(`{"a":"1","b":"2"}`)},
		{Key: "l", Type: "list", Value: json.RawMessage(`["x","y","x"]`)},
		{Key: "z", Type: "zset", Value: json.RawMessage(`[{"member":"m","score":2.5}]`)},
	} {
		if err := k.Set(ctx, db, w); err != nil {
			t.Fatalf("set %s: %v", w.Type, err)
		}
	}

	if _, err := k.Do(ctx, db, []string{"XADD", "st", "*", "f", "v"}); err != nil {
		t.Fatal(err)
	}

	dbs, err := k.Databases(ctx)
	if err != nil || !slices.ContainsFunc(dbs, func(d KVDatabase) bool { return d.Index == db && d.Keys == 5 }) {
		t.Fatalf("databases: %+v %v", dbs, err)
	}

	res, err := k.Scan(ctx, db, ScanKeys{Limit: 100})
	if err != nil || len(res.Keys) != 5 || res.Next != "" || res.Keys[2].Key != "s" || res.Keys[2].TTL <= 0 || res.Keys[0].TTL != -1 {
		t.Fatalf("scan: %+v %v", res, err)
	}

	hashes, err := k.Scan(ctx, db, ScanKeys{Type: "hash", Limit: 10})
	if err != nil || len(hashes.Keys) != 1 || hashes.Keys[0].Key != "h" {
		t.Fatalf("scan by type: %+v %v", hashes, err)
	}

	for key, want := range map[string]string{
		"s":  `"hello"`,
		"h":  `{"a":"1","b":"2"}`,
		"l":  `["x","y","x"]`,
		"z":  `[{"member":"m","score":2.5}]`,
		"st": `"f":"v"`,
	} {
		v, err := k.Get(ctx, db, key)
		if err != nil {
			t.Fatalf("get %s: %v", key, err)
		}

		b, _ := json.Marshal(v.Value)
		if key == "st" {
			if !json.Valid(b) || !strings.Contains(string(b), want) {
				t.Errorf("get %s: %s", key, b)
			}

			continue
		}

		if string(b) != want {
			t.Errorf("get %s: %s, want %s", key, b, want)
		}
	}

	if err := k.Set(ctx, db, KVWrite{Key: "h", Type: "string", Value: json.RawMessage(`"x"`), New: true}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a new key over an existing one: %v", err)
	}

	// Writing again keeps the expiry when none is given.
	if err := k.Set(ctx, db, KVWrite{Key: "s", Type: "string", Value: json.RawMessage(`"again"`)}); err != nil {
		t.Fatal(err)
	}

	if v, _ := k.Get(ctx, db, "s"); v.TTL <= 0 || v.Value != "again" {
		t.Fatalf("rewrite lost the expiry: %+v", v)
	}

	if ok, err := k.Expire(ctx, db, "s", 0); err != nil || !ok {
		t.Fatalf("persist: %v %v", ok, err)
	}

	for cmd, want := range map[string]CommandClass{
		"GET k": CommandRead, "hgetall h": CommandRead, "SET k v": CommandWrite, "DEL k": CommandWrite, "EVAL x 0": CommandWrite,
		"OBJECT ENCODING h": CommandRead, "XINFO STREAM st": CommandRead, "XGROUP CREATE st g $": CommandWrite,
		"MEMORY USAGE h": CommandRead, "FUNCTION LIST": CommandRead, "FUNCTION DELETE lib": CommandWrite,
	} {
		if got, err := k.Classify(ctx, strings.Fields(cmd)); err != nil || got != want {
			t.Errorf("classify %s: %v %v", cmd, got, err)
		}
	}

	for _, cmd := range []string{"SELECT 1", "CONFIG GET *", "BLPOP l 0", "SUBSCRIBE c", "FLUSHALL", "MULTI", "nosuchcommand",
		"OBJECT", "OBJECT NOPE k", "MEMORY PURGE", "SCRIPT FLUSH", "SCRIPT KILL", "FUNCTION KILL"} {
		if _, err := k.Classify(ctx, strings.Fields(cmd)); !errors.Is(err, ErrBadRequest) {
			t.Errorf("%s should be refused: %v", cmd, err)
		}
	}

	if reply, err := k.Do(ctx, db, []string{"HGETALL", "h"}); err != nil || len(reply.([]any)) != 4 {
		t.Fatalf("command: %v %v", reply, err)
	}

	if _, err := k.Do(ctx, db, []string{"SET", "bin", "\xff\xfe"}); err != nil {
		t.Fatal(err)
	}

	if reply, err := k.Do(ctx, db, []string{"GET", "bin"}); err != nil || reply != "base64://4=" {
		t.Fatalf("a binary reply: %#v %v", reply, err)
	}

	if v, err := k.Get(ctx, db, "bin"); err != nil || !v.Binary || v.Value != "//4=" {
		t.Fatalf("a binary value: %+v %v", v, err)
	}

	if _, err := k.Do(ctx, db, []string{"RPUSH", "binl", "ok", "\xff"}); err != nil {
		t.Fatal(err)
	}

	if v, err := k.Get(ctx, db, "binl"); err != nil || !v.Binary || v.Value.([]string)[1] != "base64:/w==" {
		t.Fatalf("a list with a binary member: %+v %v", v, err)
	}

	if _, err := k.Do(ctx, db, []string{"INCR", "h"}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("an error reply should be the user's to fix: %v", err)
	}

	if n, err := k.Delete(ctx, db, []string{"s", "h", "bin", "binl", "nope"}); err != nil || n != 4 {
		t.Fatalf("delete: %d %v", n, err)
	}

	bad := *c
	bad.Username = "nobody"

	b, _ := OpenKeyValue(&bad, "wrong")

	var ce *engine.ConnError
	if err := b.Ping(ctx); !errors.As(err, &ce) || !ce.Auth {
		t.Fatalf("a wrong account should be an auth error: %v", err)
	}
}
