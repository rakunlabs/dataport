package datastore

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterDocument(DocumentType{Type: "dynamodb", DefaultPort: 0, HostOptional: true, Check: checkDynamo, Open: openDynamo})
}

// DynamoDB: a table is a collection, an item a document. Items are plain
// JSON, with the types JSON lacks tagged as in Extended JSON: sets as
// {"$SS": […]}, {"$NS": […]} or {"$BS": […]}, binary as {"$B": "base64"};
// numbers keep their digits.
//
// Filters are PartiQL conditions, such as status = 'active' AND age > 30,
// or an object of attributes to match exactly. Statements run in PartiQL
// (SELECT, INSERT, UPDATE, DELETE). Items are written and deleted by their
// primary key.
//
// The database field is the region; the host is empty for AWS, or an
// endpoint such as http://localhost:8000 for DynamoDB Local. The account is
// an access key id and its secret: the server's own AWS credentials are
// never used.

func checkDynamo(c *store.Connection) error {
	if strings.TrimSpace(c.Database) == "" {
		return errors.New("the region is required, such as eu-central-1")
	}

	if strings.TrimSpace(c.Username) == "" && !c.UserCredentials {
		return errors.New("an access key id is required")
	}

	if _, err := dynamoEndpoint(c); err != nil {
		return err
	}

	return checkSSL(c)
}

// dynamoEndpoint is the endpoint of c, or empty for AWS's own.
func dynamoEndpoint(c *store.Connection) (string, error) {
	host := strings.TrimRight(strings.TrimSpace(c.Host), "/")
	if host == "" {
		return "", nil
	}

	scheme := "https"
	if rest, ok := strings.CutPrefix(host, "http://"); ok {
		host, scheme = rest, "http"
	} else if rest, ok := strings.CutPrefix(host, "https://"); ok {
		host = rest
	} else if c.Options["ssl"] == "" {
		// A bare host, as DynamoDB Local runs, speaks plain HTTP unless
		// TLS is turned on.
		scheme = "http"
	}

	if strings.ContainsAny(host, "/?#@") {
		return "", errors.New("the endpoint takes a host and a port, without a path")
	}

	if c.Port > 0 && !strings.Contains(host, ":") {
		host += ":" + strconv.Itoa(c.Port)
	}

	return scheme + "://" + host, nil
}

type dynamoStore struct {
	client   *dynamodb.Client
	userCred bool
}

func openDynamo(c *store.Connection, password string) (DocumentStore, error) {
	endpoint, err := dynamoEndpoint(c)
	if err != nil {
		return nil, err
	}

	client, err := engine.HTTPClient(c)
	if err != nil {
		return nil, err
	}

	if t, ok := client.Transport.(*http.Transport); ok && c.Options["ssl"] == "skip-verify" {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // admin opt-in
	}

	opts := dynamodb.Options{
		Region:      strings.TrimSpace(c.Database),
		Credentials: credentials.NewStaticCredentialsProvider(c.Username, password, ""),
		HTTPClient:  client,
	}

	if endpoint != "" {
		opts.BaseEndpoint = aws.String(endpoint)
	}

	return &dynamoStore{client: dynamodb.New(opts), userCred: c.UserCredentials}, nil
}

// fail turns an SDK error into what the server shows: a refusal by
// DynamoDB keeps its message, which names no host; a refused account or
// failing to reach it is a ConnError.
func (d *dynamoStore) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "UnrecognizedClientException", "InvalidSignatureException", "ExpiredTokenException", "MissingAuthenticationTokenException":
			return &engine.ConnError{Err: fmt.Errorf("dynamodb refused the access key; %s", api.ErrorMessage()), Auth: true, UserCredentials: d.userCred}
		}

		return refused("%s: %s", api.ErrorCode(), api.ErrorMessage())
	}

	return &engine.ConnError{Err: fmt.Errorf("dynamodb; %w", err), UserCredentials: d.userCred}
}

func (d *dynamoStore) Close() {}

func (d *dynamoStore) Ping(ctx context.Context) error {
	_, err := d.client.ListTables(ctx, &dynamodb.ListTablesInput{Limit: aws.Int32(1)})

	return d.fail(ctx, err)
}

func (d *dynamoStore) Collections(ctx context.Context) ([]DocCollection, error) {
	out := []DocCollection{}

	p := dynamodb.NewListTablesPaginator(d.client, &dynamodb.ListTablesInput{})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, d.fail(ctx, err)
		}

		for _, name := range page.TableNames {
			out = append(out, DocCollection{Name: name, Type: "table"})
		}
	}

	return out, nil
}

// keyNames are the attributes of a table's primary key, partition first.
func keyNames(t *types.TableDescription) []string {
	var hash, rng []string

	for _, k := range t.KeySchema {
		if k.KeyType == types.KeyTypeHash {
			hash = append(hash, aws.ToString(k.AttributeName))
		} else {
			rng = append(rng, aws.ToString(k.AttributeName))
		}
	}

	return append(hash, rng...)
}

func keySchemaJSON(ks []types.KeySchemaElement) json.RawMessage {
	var b bytes.Buffer

	b.WriteByte('{')

	for i, k := range ks {
		if i > 0 {
			b.WriteByte(',')
		}

		name, _ := json.Marshal(aws.ToString(k.AttributeName))
		b.Write(name)
		b.WriteString(`:"` + string(k.KeyType) + `"`)
	}

	b.WriteByte('}')

	return b.Bytes()
}

func (d *dynamoStore) describe(ctx context.Context, table string) (*types.TableDescription, error) {
	res, err := d.client.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(table)})
	if err != nil {
		return nil, d.fail(ctx, err)
	}

	return res.Table, nil
}

func (d *dynamoStore) Collection(ctx context.Context, ref DocRef) (*DocCollection, error) {
	t, err := d.describe(ctx, ref.Collection)
	if err != nil {
		return nil, err
	}

	// The primary key comes first; the workspace edits items by it.
	out := &DocCollection{Name: ref.Collection, Type: "table", Documents: t.ItemCount,
		Indexes: []DocIndex{{Name: "primary", Keys: keySchemaJSON(t.KeySchema), Unique: true}}}

	for _, g := range t.GlobalSecondaryIndexes {
		out.Indexes = append(out.Indexes, DocIndex{Name: aws.ToString(g.IndexName), Keys: keySchemaJSON(g.KeySchema)})
	}

	for _, l := range t.LocalSecondaryIndexes {
		out.Indexes = append(out.Indexes, DocIndex{Name: aws.ToString(l.IndexName), Keys: keySchemaJSON(l.KeySchema)})
	}

	scan, err := d.client.Scan(ctx, &dynamodb.ScanInput{TableName: aws.String(ref.Collection), Limit: aws.Int32(sampleSize)})
	if err != nil {
		return nil, d.fail(ctx, err)
	}

	keys := keyNames(t)
	seen := map[string][]string{}

	for _, item := range scan.Items {
		for k, v := range item {
			if tn := attrType(v); !slices.Contains(seen[k], tn) {
				seen[k] = append(seen[k], tn)
			}
		}
	}

	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}

	// The key first, the rest by name.
	slices.SortFunc(names, func(a, b string) int {
		ia, ib := slices.Index(keys, a), slices.Index(keys, b)

		switch {
		case ia >= 0 && ib >= 0:
			return ia - ib
		case ia >= 0:
			return -1
		case ib >= 0:
			return 1
		}

		return strings.Compare(a, b)
	})

	for _, k := range names {
		out.Fields = append(out.Fields, DocField{Name: k, Types: seen[k]})
	}

	return out, nil
}

func attrType(v types.AttributeValue) string {
	switch v.(type) {
	case *types.AttributeValueMemberS:
		return "S"
	case *types.AttributeValueMemberN:
		return "N"
	case *types.AttributeValueMemberBOOL:
		return "BOOL"
	case *types.AttributeValueMemberNULL:
		return "NULL"
	case *types.AttributeValueMemberM:
		return "M"
	case *types.AttributeValueMemberL:
		return "L"
	case *types.AttributeValueMemberSS:
		return "SS"
	case *types.AttributeValueMemberNS:
		return "NS"
	case *types.AttributeValueMemberBS:
		return "BS"
	case *types.AttributeValueMemberB:
		return "B"
	}

	return "?"
}

// quoteName is a PartiQL name in double quotes.
func quoteName(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// condition is the WHERE condition of a filter: a PartiQL condition as
// written, or an object of attributes to match exactly, as parameters.
func condition(filter json.RawMessage) (string, []types.AttributeValue, error) {
	f := filterOf(filter)
	if f == nil {
		return "", nil, nil
	}

	var s string
	if json.Unmarshal(f, &s) == nil {
		return strings.TrimSpace(s), nil, nil
	}

	m, err := jsonItem(f)
	if err != nil {
		return "", nil, err
	}

	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}

	slices.Sort(names)

	parts := make([]string, len(names))
	params := make([]types.AttributeValue, len(names))

	for i, k := range names {
		parts[i], params[i] = quoteName(k)+" = ?", m[k]
	}

	return strings.Join(parts, " AND "), params, nil
}

// maxStatementRounds bounds the calls of one page, as DynamoDB stops at 1
// MB read or at the limit of items it examined, before filtering.
const maxStatementRounds = 20

func (d *dynamoStore) Find(ctx context.Context, ref DocRef, req FindRequest) (*FindResult, error) {
	if filterOf(req.Sort) != nil {
		return nil, fmt.Errorf("%w: DynamoDB returns items in key order; it does not sort", ErrBadRequest)
	}

	stmt, params, err := findStatement(ref, req.Filter, req.Projection)
	if err != nil {
		return nil, err
	}

	return d.run(ctx, stmt, params, req.Cursor, req.Limit)
}

// findStatement is the PartiQL SELECT of a find.
func findStatement(ref DocRef, filter, projection json.RawMessage) (string, []types.AttributeValue, error) {
	cond, params, err := condition(filter)
	if err != nil {
		return "", nil, err
	}

	columns := "*"

	if p := filterOf(projection); p != nil {
		var m map[string]any
		_ = json.Unmarshal(p, &m)

		names := make([]string, 0, len(m))

		for k, v := range m {
			if v == false || v == float64(0) {
				return "", nil, fmt.Errorf("%w: DynamoDB projections list the attributes to keep", ErrBadRequest)
			}

			names = append(names, quoteName(k))
		}

		slices.Sort(names)

		if len(names) > 0 {
			columns = strings.Join(names, ", ")
		}
	}

	stmt := "SELECT " + columns + " FROM " + quoteName(ref.Collection)
	if cond != "" {
		stmt += " WHERE " + cond
	}

	return stmt, params, nil
}

// run runs a statement a page at a time; the cursor is DynamoDB's next
// token.
func (d *dynamoStore) run(ctx context.Context, stmt string, params []types.AttributeValue, cursor string, limit int) (*FindResult, error) {
	res := &FindResult{Documents: []json.RawMessage{}}
	token := cursor

	for range maxStatementRounds {
		in := &dynamodb.ExecuteStatementInput{Statement: aws.String(stmt), Parameters: params, Limit: aws.Int32(int32(limit - len(res.Documents)))} //nolint:gosec // at most MaxLimit
		if token != "" {
			in.NextToken = aws.String(token)
		}

		out, err := d.client.ExecuteStatement(ctx, in)
		if err != nil {
			return nil, d.fail(ctx, err)
		}

		for _, item := range out.Items {
			b, err := json.Marshal(itemJSON(item))
			if err != nil {
				return nil, err
			}

			res.Documents = append(res.Documents, b)
		}

		token = aws.ToString(out.NextToken)
		if token == "" || len(res.Documents) >= limit {
			break
		}
	}

	res.Next = token

	return res, nil
}

// maxCountRounds bounds a count, which reads the whole table.
const maxCountRounds = 1000

func (d *dynamoStore) Count(ctx context.Context, ref DocRef, filter json.RawMessage) (int64, error) {
	cond, params, err := condition(filter)
	if err != nil {
		return 0, err
	}

	// Without a condition a scan counts without returning the items.
	if cond == "" {
		var n int64

		p := dynamodb.NewScanPaginator(d.client, &dynamodb.ScanInput{TableName: aws.String(ref.Collection), Select: types.SelectCount})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return 0, d.fail(ctx, err)
			}

			n += int64(page.Count)
		}

		return n, nil
	}

	t, err := d.describe(ctx, ref.Collection)
	if err != nil {
		return 0, err
	}

	stmt := "SELECT " + quoteName(keyNames(t)[0]) + " FROM " + quoteName(ref.Collection) + " WHERE " + cond

	var (
		n     int64
		token string
	)

	for range maxCountRounds {
		in := &dynamodb.ExecuteStatementInput{Statement: aws.String(stmt), Parameters: params}
		if token != "" {
			in.NextToken = aws.String(token)
		}

		out, err := d.client.ExecuteStatement(ctx, in)
		if err != nil {
			return 0, d.fail(ctx, err)
		}

		n += int64(len(out.Items))

		if token = aws.ToString(out.NextToken); token == "" {
			return n, nil
		}
	}

	return 0, refused("too many items to count; narrow the filter")
}

func (d *dynamoStore) Aggregate(context.Context, DocRef, json.RawMessage, int) ([]json.RawMessage, error) {
	return nil, fmt.Errorf("%w: DynamoDB has no aggregation pipelines; run a PartiQL statement instead", ErrBadRequest)
}

func (d *dynamoStore) Insert(ctx context.Context, ref DocRef, docs []json.RawMessage) (*WriteResult, error) {
	t, err := d.describe(ctx, ref.Collection)
	if err != nil {
		return nil, err
	}

	keys := keyNames(t)
	out := &WriteResult{}

	for i, doc := range docs {
		item, err := jsonItem(doc)
		if err != nil {
			return out, fmt.Errorf("item %d: %w", i+1, err)
		}

		key, err := itemKey(item, keys)
		if err != nil {
			return out, fmt.Errorf("item %d: %w", i+1, err)
		}

		// An insert does not replace an item with the same key.
		_, err = d.client.PutItem(ctx, &dynamodb.PutItemInput{
			TableName: aws.String(ref.Collection), Item: item,
			ConditionExpression:      aws.String("attribute_not_exists(#k)"),
			ExpressionAttributeNames: map[string]string{"#k": keys[0]},
		})
		if err != nil {
			return out, d.fail(ctx, err)
		}

		b, _ := json.Marshal(itemJSON(key))
		out.InsertedIDs = append(out.InsertedIDs, b)
	}

	return out, nil
}

// itemKey is the primary key of an item, which must hold it.
func itemKey(item map[string]types.AttributeValue, keys []string) (map[string]types.AttributeValue, error) {
	key := make(map[string]types.AttributeValue, len(keys))

	for _, k := range keys {
		v, ok := item[k]
		if !ok {
			return nil, fmt.Errorf("%w: the key attribute %q is missing", ErrBadRequest, k)
		}

		key[k] = v
	}

	return key, nil
}

// keyFilter is the item key a filter names; it must name the primary key
// and nothing else.
func (d *dynamoStore) keyFilter(ctx context.Context, table string, filter json.RawMessage) (map[string]types.AttributeValue, []string, error) {
	var s string
	if json.Unmarshal(filter, &s) == nil {
		return nil, nil, fmt.Errorf("%w: give the item's primary key as an object; for conditions run a PartiQL statement", ErrBadRequest)
	}

	t, err := d.describe(ctx, table)
	if err != nil {
		return nil, nil, err
	}

	keys := keyNames(t)

	f, err := jsonItem(filter)
	if err != nil {
		return nil, nil, err
	}

	key, err := itemKey(f, keys)
	if err != nil {
		return nil, nil, err
	}

	if len(f) != len(keys) {
		return nil, nil, fmt.Errorf("%w: give only the primary key (%s); for conditions run a PartiQL statement", ErrBadRequest, strings.Join(keys, ", "))
	}

	return key, keys, nil
}

func (d *dynamoStore) Update(ctx context.Context, ref DocRef, req UpdateRequest) (*WriteResult, error) {
	if filterOf(req.Replace) == nil || req.Many {
		return nil, fmt.Errorf("%w: DynamoDB items are replaced whole by their key; for other changes run a PartiQL UPDATE statement", ErrBadRequest)
	}

	key, keys, err := d.keyFilter(ctx, ref.Collection, req.Filter)
	if err != nil {
		return nil, err
	}

	item, err := jsonItem(req.Replace)
	if err != nil {
		return nil, err
	}

	// The replacement keeps the key it replaces.
	for k, v := range key {
		if old, ok := item[k]; ok && !sameAttr(old, v) {
			return nil, fmt.Errorf("%w: the key attribute %q cannot change; insert a new item instead", ErrBadRequest, k)
		}

		item[k] = v
	}

	_, err = d.client.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: aws.String(ref.Collection), Item: item,
		ConditionExpression:      aws.String("attribute_exists(#k)"),
		ExpressionAttributeNames: map[string]string{"#k": keys[0]},
	})

	var ccf *types.ConditionalCheckFailedException
	if errors.As(err, &ccf) {
		return &WriteResult{}, nil
	}

	if err != nil {
		return nil, d.fail(ctx, err)
	}

	return &WriteResult{Matched: 1, Modified: 1}, nil
}

func sameAttr(a, b types.AttributeValue) bool {
	x, _ := json.Marshal(attrJSON(a))
	y, _ := json.Marshal(attrJSON(b))

	return bytes.Equal(x, y)
}

func (d *dynamoStore) Delete(ctx context.Context, ref DocRef, filter json.RawMessage, many bool) (*WriteResult, error) {
	if many {
		return nil, fmt.Errorf("%w: DynamoDB deletes items one by one by their key; for conditions run a PartiQL DELETE statement", ErrBadRequest)
	}

	key, _, err := d.keyFilter(ctx, ref.Collection, filter)
	if err != nil {
		return nil, err
	}

	out, err := d.client.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(ref.Collection), Key: key, ReturnValues: types.ReturnValueAllOld})
	if err != nil {
		return nil, d.fail(ctx, err)
	}

	res := &WriteResult{}
	if len(out.Attributes) > 0 {
		res.Deleted = 1
	}

	return res, nil
}

func (d *dynamoStore) Statement(ctx context.Context, req StatementRequest) (*FindResult, error) {
	if !d.StatementWrites(req.Statement) {
		return d.run(ctx, req.Statement, nil, req.Cursor, req.Limit)
	}

	_, err := d.client.ExecuteStatement(ctx, &dynamodb.ExecuteStatementInput{Statement: aws.String(req.Statement)})
	if err != nil {
		return nil, d.fail(ctx, err)
	}

	return &FindResult{Documents: []json.RawMessage{}}, nil
}

// StatementWrites tells a PartiQL statement that is not a SELECT.
func (d *dynamoStore) StatementWrites(statement string) bool {
	fields := strings.Fields(statement)

	return len(fields) == 0 || !strings.EqualFold(fields[0], "SELECT")
}

// ////////////////////////////////////////////
// items and JSON

func itemJSON(item map[string]types.AttributeValue) map[string]any {
	out := make(map[string]any, len(item))
	for k, v := range item {
		out[k] = attrJSON(v)
	}

	return out
}

func attrJSON(v types.AttributeValue) any {
	switch t := v.(type) {
	case *types.AttributeValueMemberS:
		return t.Value
	case *types.AttributeValueMemberN:
		return json.Number(t.Value)
	case *types.AttributeValueMemberBOOL:
		return t.Value
	case *types.AttributeValueMemberNULL:
		return nil
	case *types.AttributeValueMemberM:
		return itemJSON(t.Value)
	case *types.AttributeValueMemberL:
		out := make([]any, len(t.Value))
		for i, e := range t.Value {
			out[i] = attrJSON(e)
		}

		return out
	case *types.AttributeValueMemberSS:
		return map[string]any{"$SS": t.Value}
	case *types.AttributeValueMemberNS:
		nums := make([]json.Number, len(t.Value))
		for i, n := range t.Value {
			nums[i] = json.Number(n)
		}

		return map[string]any{"$NS": nums}
	case *types.AttributeValueMemberBS:
		bs := make([]string, len(t.Value))
		for i, b := range t.Value {
			bs[i] = base64.StdEncoding.EncodeToString(b)
		}

		return map[string]any{"$BS": bs}
	case *types.AttributeValueMemberB:
		return map[string]any{"$B": base64.StdEncoding.EncodeToString(t.Value)}
	}

	return nil
}

// jsonItem reads a JSON object as an item, keeping numbers exact.
func jsonItem(b json.RawMessage) (map[string]types.AttributeValue, error) {
	var m map[string]any
	if decode(b, &m) != nil || m == nil {
		return nil, fmt.Errorf("%w: an item must be a JSON object", ErrBadRequest)
	}

	out := make(map[string]types.AttributeValue, len(m))

	for k, v := range m {
		av, err := jsonAttr(v)
		if err != nil {
			return nil, fmt.Errorf("%w: attribute %q: %v", ErrBadRequest, k, err) //nolint:errorlint // one wrapped error
		}

		out[k] = av
	}

	return out, nil
}

func jsonAttr(v any) (types.AttributeValue, error) {
	switch t := v.(type) {
	case nil:
		return &types.AttributeValueMemberNULL{Value: true}, nil
	case string:
		return &types.AttributeValueMemberS{Value: t}, nil
	case json.Number:
		return &types.AttributeValueMemberN{Value: t.String()}, nil
	case bool:
		return &types.AttributeValueMemberBOOL{Value: t}, nil
	case []any:
		l := make([]types.AttributeValue, len(t))

		for i, e := range t {
			av, err := jsonAttr(e)
			if err != nil {
				return nil, err
			}

			l[i] = av
		}

		return &types.AttributeValueMemberL{Value: l}, nil
	case map[string]any:
		if len(t) == 1 {
			for tag, e := range t {
				if av, ok, err := taggedAttr(tag, e); ok {
					return av, err
				}
			}
		}

		m := make(map[string]types.AttributeValue, len(t))

		for k, e := range t {
			av, err := jsonAttr(e)
			if err != nil {
				return nil, err
			}

			m[k] = av
		}

		return &types.AttributeValueMemberM{Value: m}, nil
	}

	return nil, fmt.Errorf("unsupported value %T", v)
}

// taggedAttr reads a set or binary value tagged as {"$SS": […]}; ok is
// false for an ordinary map.
func taggedAttr(tag string, v any) (types.AttributeValue, bool, error) {
	strs := func() ([]string, error) {
		l, ok := v.([]any)
		if !ok || len(l) == 0 {
			return nil, fmt.Errorf("%s takes a non-empty array", tag)
		}

		out := make([]string, len(l))

		for i, e := range l {
			switch s := e.(type) {
			case string:
				out[i] = s
			case json.Number:
				out[i] = s.String()
			default:
				return nil, fmt.Errorf("%s takes strings or numbers", tag)
			}
		}

		return out, nil
	}

	switch tag {
	case "$SS":
		l, err := strs()

		return &types.AttributeValueMemberSS{Value: l}, true, err
	case "$NS":
		l, err := strs()

		return &types.AttributeValueMemberNS{Value: l}, true, err
	case "$BS":
		l, err := strs()
		if err != nil {
			return nil, true, err
		}

		bs := make([][]byte, len(l))
		for i, s := range l {
			if bs[i], err = base64.StdEncoding.DecodeString(s); err != nil {
				return nil, true, errors.New("$BS takes base64 strings")
			}
		}

		return &types.AttributeValueMemberBS{Value: bs}, true, nil
	case "$B":
		s, ok := v.(string)

		b, err := base64.StdEncoding.DecodeString(s)
		if !ok || err != nil {
			return nil, true, errors.New("$B takes a base64 string")
		}

		return &types.AttributeValueMemberB{Value: b}, true, nil
	}

	return nil, false, nil
}

// ExportDocuments streams every item a find or a SELECT statement returns,
// following DynamoDB's pages to the end.
func (d *dynamoStore) ExportDocuments(ctx context.Context, req ExportDocuments, fn func(doc json.RawMessage) error) error {
	if filterOf(req.Pipeline) != nil {
		return fmt.Errorf("%w: DynamoDB has no aggregation pipelines; export a PartiQL SELECT instead", ErrBadRequest)
	}

	stmt := strings.TrimSpace(req.Statement)

	var params []types.AttributeValue

	if stmt == "" {
		if filterOf(req.Sort) != nil {
			return fmt.Errorf("%w: DynamoDB returns items in key order; it does not sort", ErrBadRequest)
		}

		var err error

		stmt, params, err = findStatement(req.Ref, req.Filter, req.Projection)
		if err != nil {
			return err
		}
	} else if d.StatementWrites(stmt) {
		return fmt.Errorf("%w: only a SELECT statement can be exported", ErrBadRequest)
	}

	var token string

	for {
		in := &dynamodb.ExecuteStatementInput{Statement: aws.String(stmt), Parameters: params}
		if token != "" {
			in.NextToken = aws.String(token)
		}

		out, err := d.client.ExecuteStatement(ctx, in)
		if err != nil {
			return d.fail(ctx, err)
		}

		for _, item := range out.Items {
			b, err := json.Marshal(itemJSON(item))
			if err != nil {
				return err
			}

			if err := fn(b); err != nil {
				return err
			}
		}

		token = aws.ToString(out.NextToken)
		if token == "" {
			return nil
		}
	}
}
