package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestMongoURI(t *testing.T) {
	for _, tc := range []struct {
		host    string
		port    int
		options map[string]string
		want    string
		err     string
	}{
		{host: "db", want: "mongodb://db:27017/"},
		{host: "db", port: 27018, want: "mongodb://db:27018/"},
		{host: "a,b:27019", want: "mongodb://a:27017,b:27019/"},
		{host: "cluster0.abc.mongodb.net", options: map[string]string{"srv": "true"}, want: "mongodb+srv://cluster0.abc.mongodb.net/"},
		{host: "db", options: map[string]string{"params": "authSource=app&replicaSet=rs0"}, want: "mongodb://db:27017/?authSource=app&replicaSet=rs0"},
		{host: "db", options: map[string]string{"params": "authSource=app\nreplicaSet=rs0\n"}, want: "mongodb://db:27017/?authSource=app&replicaSet=rs0"},
		{host: "mongodb+srv://cluster0.abc.mongodb.net/?retryWrites=true", options: map[string]string{"params": "appName=x"},
			want: "mongodb+srv://cluster0.abc.mongodb.net/?appName=x&retryWrites=true"},
		{host: "mongodb://user:secret@db/", err: "username and password"},
		{host: "db", options: map[string]string{"params": "password=x"}, err: "username and password"},
		{host: "db/admin", err: "host names"},
		{host: "mongodb://a,b", options: map[string]string{"params": "replicaSet=rs0"}, want: "mongodb://a,b/?replicaSet=rs0"},
		// Options that sign in with the server's own identity or read its files.
		{host: "db", options: map[string]string{"params": "authMechanism=MONGODB-OIDC\nauthMechanismProperties=ENVIRONMENT:k8s"}, err: "not allowed"},
		{host: "db", options: map[string]string{"params": "tlsCAFile=/etc/passwd"}, err: "not allowed"},
		{host: "mongodb://db/?authMechanism=MONGODB-AWS", err: "not allowed"},
	} {
		c := &store.Connection{Host: tc.host, Port: tc.port, Options: tc.options}

		got, err := mongoURI(c)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: want error %q, got %q %v", tc.host, tc.err, got, err)
			}

			continue
		}

		if err != nil || got != tc.want {
			t.Errorf("%s: got %q %v, want %q", tc.host, got, err, tc.want)
		}
	}
}

func TestMongoAuthSource(t *testing.T) {
	for uri, want := range map[string]string{
		"mongodb://db:27017/":                           "admin",
		"mongodb://db:27017/?authSource=app":            "app",
		"mongodb://db:27017/?authsource=app&appName=x":  "app",
		"mongodb+srv://c.example.net/?retryWrites=true": "admin",
	} {
		if got := authSource(uri); got != want {
			t.Errorf("%s: %q, want %q", uri, got, want)
		}
	}
}

func TestDocumentChecks(t *testing.T) {
	bad := func(name string, err error) {
		t.Helper()

		if !errors.Is(err, ErrBadRequest) {
			t.Errorf("%s: want a bad request, got %v", name, err)
		}
	}

	ok := func(name string, err error) {
		t.Helper()

		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	f := FindRequest{Limit: 5000}
	ok("find", CheckFind(&f))

	if f.Limit != MaxLimit {
		t.Errorf("limit not clamped: %d", f.Limit)
	}

	bad("find array filter", CheckFind(&FindRequest{Filter: json.RawMessage(`[1]`)}))
	bad("find bad filter", CheckFind(&FindRequest{Filter: json.RawMessage(`1`)}))

	bad("no documents", CheckDocuments(nil))
	bad("not an object", CheckDocuments([]json.RawMessage{json.RawMessage(`"x"`)}))
	ok("documents", CheckDocuments([]json.RawMessage{json.RawMessage(`{"a":1}`)}))

	bad("update without filter", CheckUpdate(&UpdateRequest{Update: json.RawMessage(`{"$set":{"a":1}}`)}))
	bad("update many of all", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{}`), Update: json.RawMessage(`{"$set":{"a":1}}`), Many: true}))
	bad("update and replace", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{}`), Update: json.RawMessage(`{}`), Replace: json.RawMessage(`{}`)}))
	bad("replace many", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Replace: json.RawMessage(`{}`), Many: true}))
	bad("update without operators", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Update: json.RawMessage(`{"status":"done"}`)}))
	bad("empty update", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Update: json.RawMessage(`{}`)}))
	bad("replacement with operators", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Replace: json.RawMessage(`{"$set":{"a":2}}`)}))
	bad("update a string", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Update: json.RawMessage(`"x"`)}))
	ok("update one of any", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{}`), Update: json.RawMessage(`{"$set":{"a":1}}`)}))
	ok("update pipeline", CheckUpdate(&UpdateRequest{Filter: json.RawMessage(`{"a":1}`), Update: json.RawMessage(`[{"$set":{"b":1}}]`), Many: true}))

	bad("delete many of all", CheckDocDelete(json.RawMessage(`{}`), true))
	bad("delete without filter", CheckDocDelete(nil, false))
	ok("delete one", CheckDocDelete(json.RawMessage(`{"a":1}`), false))

	if w, err := CheckPipeline(json.RawMessage(`[{"$match":{}},{"$out":"x"}]`)); err != nil || !w {
		t.Errorf("$out pipeline: %v %v", w, err)
	}

	if w, err := CheckPipeline(json.RawMessage(`[{"$match":{}}]`)); err != nil || w {
		t.Errorf("read pipeline: %v %v", w, err)
	}

	_, err := CheckPipeline(json.RawMessage(`[{"$match":{},"$limit":1}]`))
	bad("two operators", err)
}

func TestExtendedJSON(t *testing.T) {
	d, err := bsonDoc("filter", json.RawMessage(`{"_id":{"$oid":"65a1b2c3d4e5f60718293a4b"},"at":{"$date":"2026-01-02T03:04:05Z"},"n":{"$numberLong":"7"}}`))
	if err != nil {
		t.Fatal(err)
	}

	out, err := extJSON(d)
	if err != nil {
		t.Fatal(err)
	}

	want := `{"_id":{"$oid":"65a1b2c3d4e5f60718293a4b"},"at":{"$date":"2026-01-02T03:04:05Z"},"n":{"$numberLong":"7"}}`
	if string(out) != want {
		t.Errorf("got %s\nwant %s", out, want)
	}

	// Numbers keep their type through a read and a write back, even as
	// JavaScript would parse and print them.
	typed := bson.D{{Key: "i32", Value: int32(5)}, {Key: "i64", Value: int64(5)}, {Key: "big", Value: int64(9007199254740993)},
		{Key: "whole", Value: 10.0}, {Key: "half", Value: 1.5}, {Key: "nested", Value: bson.A{int64(1), bson.D{{Key: "x", Value: 2.0}}}}}

	out, err = extJSON(typed)
	if err != nil {
		t.Fatal(err)
	}

	back, err := bsonDoc("document", out)
	if err != nil {
		t.Fatal(err)
	}

	for i, e := range back {
		if a, b := fmt.Sprintf("%T %v", e.Value, e.Value), fmt.Sprintf("%T %v", typed[i].Value, typed[i].Value); a != b {
			t.Errorf("%s: %s, want %s (written %s)", e.Key, a, b, out)
		}
	}

	if _, err := bsonDoc("filter", json.RawMessage(`{"_id":{"$oid":"nope"}}`)); !errors.Is(err, ErrBadRequest) {
		t.Errorf("bad ObjectId: %v", err)
	}

	id, err := extJSONValue(d[0].Value)
	if err != nil || string(id) != `{"$oid":"65a1b2c3d4e5f60718293a4b"}` {
		t.Errorf("value: %s %v", id, err)
	}
}

func TestMongoRegistered(t *testing.T) {
	if engine.KindOf("mongodb") != engine.KindDocument {
		t.Fatalf("kind %q", engine.KindOf("mongodb"))
	}

	if !engine.SupportsProxy("mongodb") {
		t.Error("mongodb should take a proxy")
	}
}

// TestMongoLive runs against DATAPORT_TEST_MONGODB (host:port) with an
// account in DATAPORT_TEST_MONGODB_USER and _PASSWORD, or none.
func TestMongoLive(t *testing.T) {
	c := liveConn(t, "DATAPORT_TEST_MONGODB", "mongodb")
	c.ID, c.Database = "live", "dataport_test"

	d, err := OpenDocument(c, os.Getenv("DATAPORT_TEST_MONGODB_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ref := DocRef{Collection: "people"}
	all := json.RawMessage(`{"_id":{"$exists":true}}`)

	if err := d.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	_, _ = d.Delete(ctx, ref, all, true)

	ins, err := d.Insert(ctx, ref, []json.RawMessage{
		json.RawMessage(`{"name":"ada","age":36,"at":{"$date":"2026-01-02T00:00:00Z"}}`),
		json.RawMessage(`{"name":"alan","age":41}`),
		json.RawMessage(`{"_id":"g","name":"grace","age":85,"tags":["navy"]}`),
	})
	if err != nil || len(ins.InsertedIDs) != 3 || string(ins.InsertedIDs[2]) != `"g"` {
		t.Fatalf("insert: %+v %v", ins, err)
	}

	list, err := d.Collections(ctx)
	if err != nil || !hasCollection(list, "dataport_test", "people") {
		t.Fatalf("collections: %+v %v", list, err)
	}

	col, err := d.Collection(ctx, ref)
	if err != nil || col.Documents == nil || *col.Documents != 3 || len(col.Indexes) == 0 || col.Fields[0].Name != "_id" {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`{"age":{"$gt":30}}`), Sort: json.RawMessage(`{"age":1}`), Limit: 2})
	if err != nil || len(page.Documents) != 2 || page.Next != "2" || !strings.Contains(string(page.Documents[0]), `"$date"`) {
		t.Fatalf("find: %s %v", page.Documents, err)
	}

	rest, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`{"age":{"$gt":30}}`), Sort: json.RawMessage(`{"age":1}`), Limit: 2, Cursor: page.Next})
	if err != nil || len(rest.Documents) != 1 || rest.Next != "" {
		t.Fatalf("next page: %s %v", rest.Documents, err)
	}

	if n, err := d.Count(ctx, ref, json.RawMessage(`{"name":{"$regex":"^a"}}`)); err != nil || n != 2 {
		t.Fatalf("count: %d %v", n, err)
	}

	agg, err := d.Aggregate(ctx, ref, json.RawMessage(`[{"$group":{"_id":null,"total":{"$sum":"$age"}}}]`), 10)
	if err != nil || len(agg) != 1 || !strings.Contains(string(agg[0]), `"total":162`) {
		t.Fatalf("aggregate: %s %v", agg, err)
	}

	up, err := d.Update(ctx, ref, UpdateRequest{Filter: json.RawMessage(`{"age":{"$lt":50}}`), Update: json.RawMessage(`{"$inc":{"age":1}}`), Many: true})
	if err != nil || up.Matched != 2 || up.Modified != 2 {
		t.Fatalf("update: %+v %v", up, err)
	}

	rep, err := d.Update(ctx, ref, UpdateRequest{Filter: json.RawMessage(`{"_id":"g"}`), Replace: json.RawMessage(`{"name":"grace hopper"}`)})
	if err != nil || rep.Modified != 1 {
		t.Fatalf("replace: %+v %v", rep, err)
	}

	if _, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`{"$bogus":1}`), Limit: 1}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a refused query should be the user's to fix: %v", err)
	}

	del, err := d.Delete(ctx, ref, all, true)
	if err != nil || del.Deleted != 3 {
		t.Fatalf("delete: %+v %v", del, err)
	}

	bad := *c
	bad.Username = "nobody"

	b, _ := OpenDocument(&bad, "wrong")

	var ce *engine.ConnError
	if err := b.Ping(ctx); !errors.As(err, &ce) || !ce.Auth {
		t.Fatalf("a wrong account should be an auth error: %v", err)
	}
}

func hasCollection(list []DocCollection, db, name string) bool {
	for _, c := range list {
		if c.Database == db && c.Name == name {
			return true
		}
	}

	return false
}
