package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestDynamoItemJSON(t *testing.T) {
	in := json.RawMessage(`{"id":"a","n":12345678901234567890,"ok":true,"none":null,"tags":{"$SS":["x","y"]},"nums":{"$NS":[1,2.5]},
"bin":{"$B":"aGk="},"m":{"inner":[1,"two"]}}`)

	item, err := jsonItem(in)
	if err != nil {
		t.Fatal(err)
	}

	if n, ok := item["n"].(*types.AttributeValueMemberN); !ok || n.Value != "12345678901234567890" {
		t.Errorf("a number lost its digits: %#v", item["n"])
	}

	if _, ok := item["tags"].(*types.AttributeValueMemberSS); !ok {
		t.Errorf("a string set: %#v", item["tags"])
	}

	if b, ok := item["bin"].(*types.AttributeValueMemberB); !ok || string(b.Value) != "hi" {
		t.Errorf("binary: %#v", item["bin"])
	}

	back, _ := json.Marshal(itemJSON(item))

	var a, b map[string]any
	_ = json.Unmarshal(in, &a)
	_ = json.Unmarshal(back, &b)

	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)

	if string(x) != string(y) {
		t.Errorf("round trip:\n%s\n%s", x, y)
	}

	if _, err := jsonItem(json.RawMessage(`{"s":{"$SS":[]}}`)); !errors.Is(err, ErrBadRequest) {
		t.Errorf("an empty set: %v", err)
	}

	cond, params, err := condition(json.RawMessage(`{"b":"x","a":1}`))
	if err != nil || cond != `"a" = ? AND "b" = ?` || len(params) != 2 {
		t.Errorf("object filter: %q %v %v", cond, params, err)
	}

	if cond, _, _ := condition(json.RawMessage(`"age > 3"`)); cond != "age > 3" {
		t.Errorf("expression filter: %q", cond)
	}

	if engine.KindOf("dynamodb") != engine.KindDocument {
		t.Error("dynamodb should be a document type")
	}

	if err := checkDynamo(&store.Connection{Username: "k", Options: map[string]string{}}); err == nil {
		t.Error("a region should be required")
	}

	if err := checkDynamo(&store.Connection{Database: "eu-central-1", Options: map[string]string{}}); err == nil {
		t.Error("an access key should be required")
	}

	for host, want := range map[string]string{"": "", "localhost:8000": "http://localhost:8000", "https://ddb.example.com": "https://ddb.example.com"} {
		if got, err := dynamoEndpoint(&store.Connection{Host: host, Options: map[string]string{}}); err != nil || got != want {
			t.Errorf("%q: %q %v", host, got, err)
		}
	}
}

// TestDynamoLive runs against DynamoDB Local at DATAPORT_TEST_DYNAMODB
// (host:port).
func TestDynamoLive(t *testing.T) {
	addr := os.Getenv("DATAPORT_TEST_DYNAMODB")
	if addr == "" {
		t.Skip("DATAPORT_TEST_DYNAMODB is not set")
	}

	c := &store.Connection{DBType: "dynamodb", Host: addr, Database: "us-east-1", Username: "local", Options: map[string]string{}}

	d, err := OpenDocument(c, "local")
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	ds := d.(*dynamoStore) //nolint:forcetypeassert // the dynamodb type

	_, _ = ds.client.DeleteTable(ctx, &dynamodb.DeleteTableInput{TableName: aws.String("orders")})

	if _, err := ds.client.CreateTable(ctx, &dynamodb.CreateTableInput{
		TableName: aws.String("orders"),
		AttributeDefinitions: []types.AttributeDefinition{
			{AttributeName: aws.String("customer"), AttributeType: types.ScalarAttributeTypeS},
			{AttributeName: aws.String("id"), AttributeType: types.ScalarAttributeTypeN},
		},
		KeySchema: []types.KeySchemaElement{
			{AttributeName: aws.String("customer"), KeyType: types.KeyTypeHash},
			{AttributeName: aws.String("id"), KeyType: types.KeyTypeRange},
		},
		BillingMode: types.BillingModePayPerRequest,
	}); err != nil {
		t.Fatal(err)
	}

	ref := DocRef{Collection: "orders"}

	ins, err := d.Insert(ctx, ref, []json.RawMessage{
		json.RawMessage(`{"customer":"ada","id":1,"total":10,"status":"open","tags":{"$SS":["a"]}}`),
		json.RawMessage(`{"customer":"ada","id":2,"total":25.5,"status":"done"}`),
		json.RawMessage(`{"customer":"bob","id":1,"total":7,"status":"open"}`),
	})
	if err != nil || len(ins.InsertedIDs) != 3 {
		t.Fatalf("insert: %+v %v", ins, err)
	}

	if _, err := d.Insert(ctx, ref, []json.RawMessage{json.RawMessage(`{"customer":"bob","id":1}`)}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("an insert over an existing item should be refused: %v", err)
	}

	if err := d.Ping(ctx); err != nil {
		t.Fatal(err)
	}

	// An export reads every item a find or a SELECT matches.
	exp := d.(DocumentExporter) //nolint:forcetypeassert // dynamodb exports

	var exported []string

	collect := func(doc json.RawMessage) error {
		exported = append(exported, string(doc))

		return nil
	}

	if err := exp.ExportDocuments(ctx, ExportDocuments{Ref: ref, Filter: json.RawMessage(`"status = 'open'"`)}, collect); err != nil || len(exported) != 2 {
		t.Fatalf("export: %v %v", exported, err)
	}

	exported = nil

	if err := exp.ExportDocuments(ctx, ExportDocuments{Statement: `SELECT "id" FROM "orders" WHERE "customer" = 'ada'`}, collect); err != nil || len(exported) != 2 {
		t.Fatalf("export of a statement: %v %v", exported, err)
	}

	if err := exp.ExportDocuments(ctx, ExportDocuments{Statement: `DELETE FROM "orders" WHERE "customer" = 'ada' AND "id" = 1`}, collect); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("export of a write: %v", err)
	}

	list, err := d.Collections(ctx)
	if err != nil || len(list) == 0 {
		t.Fatalf("collections: %+v %v", list, err)
	}

	col, err := d.Collection(ctx, ref)
	if err != nil || col.Indexes[0].Name != "primary" || string(col.Indexes[0].Keys) != `{"customer":"HASH","id":"RANGE"}` ||
		col.Fields[0].Name != "customer" || col.Fields[1].Name != "id" {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`"status = 'open'"`), Limit: 1})
	if err != nil || len(page.Documents) != 1 || page.Next == "" {
		t.Fatalf("find: %s %q %v", page.Documents, page.Next, err)
	}

	rest, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`"status = 'open'"`), Limit: 10, Cursor: page.Next})
	if err != nil || len(rest.Documents) != 1 {
		t.Fatalf("next page: %s %v", rest.Documents, err)
	}

	byObject, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(`{"customer":"ada","id":1}`), Projection: json.RawMessage(`{"tags":1}`), Limit: 10})
	if err != nil || len(byObject.Documents) != 1 || string(byObject.Documents[0]) != `{"tags":{"$SS":["a"]}}` {
		t.Fatalf("find by object: %s %v", byObject.Documents, err)
	}

	// A filter goes after WHERE of a SELECT: it cannot become another
	// statement.
	for _, f := range []string{`"1=1; DELETE FROM \"orders\""`, `"1=1 UNION SELECT * FROM \"orders\""`} {
		if _, err := d.Find(ctx, ref, FindRequest{Filter: json.RawMessage(f), Limit: 10}); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("filter %s: %v", f, err)
		}
	}

	if n, err := d.Count(ctx, ref, nil); err != nil || n != 3 {
		t.Fatalf("count: %d %v", n, err)
	}

	if n, err := d.Count(ctx, ref, json.RawMessage(`"total > 8"`)); err != nil || n != 2 {
		t.Fatalf("count with a condition: %d %v", n, err)
	}

	up, err := d.Update(ctx, ref, UpdateRequest{Filter: json.RawMessage(`{"customer":"ada","id":2}`), Replace: json.RawMessage(`{"total":30,"status":"done"}`)})
	if err != nil || up.Modified != 1 {
		t.Fatalf("replace: %+v %v", up, err)
	}

	if _, err := d.Update(ctx, ref, UpdateRequest{Filter: json.RawMessage(`{"customer":"ada","id":2}`), Replace: json.RawMessage(`{"customer":"zed"}`)}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a replacement that changes the key: %v", err)
	}

	if _, err := d.Update(ctx, ref, UpdateRequest{Filter: json.RawMessage(`{"status":"done"}`), Update: json.RawMessage(`{"$set":{}}`)}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("update operators: %v", err)
	}

	st := d.(StatementStore) //nolint:forcetypeassert // dynamodb runs statements

	if !st.StatementWrites("update x set a=1") || st.StatementWrites("  select * from x") || !st.StatementWrites("") {
		t.Error("statement classification")
	}

	// A statement read as SELECT runs as one: it cannot carry a write.
	if _, err := st.Statement(ctx, StatementRequest{Statement: `SELECT * FROM "orders"; DELETE FROM "orders" WHERE "customer" = 'bob' AND "id" = 1`, Limit: 5}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("two statements: %v", err)
	}

	if _, err := st.Statement(ctx, StatementRequest{Statement: `UPDATE "orders" SET "status" = 'closed' WHERE "customer" = 'bob' AND "id" = 1`}); err != nil {
		t.Fatal(err)
	}

	sel, err := st.Statement(ctx, StatementRequest{Statement: `SELECT "status" FROM "orders" WHERE "customer" = 'bob'`, Limit: 10})
	if err != nil || len(sel.Documents) != 1 || !strings.Contains(string(sel.Documents[0]), "closed") {
		t.Fatalf("select: %s %v", sel.Documents, err)
	}

	if _, err := d.Delete(ctx, ref, json.RawMessage(`{"status":"open"}`), false); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a delete by other than the key: %v", err)
	}

	del, err := d.Delete(ctx, ref, json.RawMessage(`{"customer":"ada","id":1}`), false)
	if err != nil || del.Deleted != 1 {
		t.Fatalf("delete: %+v %v", del, err)
	}

	if _, err := d.Find(ctx, DocRef{Collection: "missing"}, FindRequest{Limit: 1}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("a missing table should be the user's to fix: %v", err)
	}
}
