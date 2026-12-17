package datastore

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/topology"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterDocument(DocumentType{Type: "mongodb", DefaultPort: 27017, Params: true, Check: checkMongo, Open: openMongo})
}

// MongoDB: a database holds collections of documents. Documents, filters,
// sorts and updates are Extended JSON in its relaxed form, as mongosh and
// Compass show them: {"_id": {"$oid": "…"}, "at": {"$date": "…"}}.
//
// The host is a host name, a list of them (a,b:27018), or a mongodb:// or
// mongodb+srv:// connection string without an account; the account goes
// in username and password. The "params" option adds connection string
// parameters such as authSource=app&replicaSet=rs0. The account signs in
// against the admin database unless authSource names another.
//
// The driver keeps a pool per client, so clients are kept between calls
// (see clients).

func checkMongo(c *store.Connection) error {
	if err := checkSSL(c); err != nil {
		return err
	}

	_, err := mongoURI(c)

	return err
}

// mongoParams are the connection string options the "params" option may
// set, in lower case. Others are refused: authentication mechanisms that
// sign in with the dataport server's own identity (MONGODB-OIDC from its
// Kubernetes or cloud token, MONGODB-AWS from its role) and send it to the
// host, and TLS options that read files on the server.
var mongoParams = map[string]bool{
	"authsource": true, "replicaset": true, "directconnection": true, "loadbalanced": true, "appname": true,
	"readpreference": true, "readpreferencetags": true, "maxstalenessseconds": true, "readconcernlevel": true,
	"w": true, "journal": true, "wtimeoutms": true, "retrywrites": true, "retryreads": true,
	"compressors": true, "zlibcompressionlevel": true,
	"connecttimeoutms": true, "sockettimeoutms": true, "serverselectiontimeoutms": true, "heartbeatfrequencyms": true,
	"localthresholdms": true, "maxpoolsize": true, "minpoolsize": true, "maxidletimems": true, "maxconnecting": true,
	"waitqueuetimeoutms": true, "timeoutms": true,
}

// mongoURI is the connection string of c, without its account.
func mongoURI(c *store.Connection) (string, error) {
	host := strings.TrimSpace(c.Host)

	var u *url.URL

	if strings.HasPrefix(host, "mongodb://") || strings.HasPrefix(host, "mongodb+srv://") {
		var err error
		if u, err = url.Parse(host); err != nil {
			return "", errors.New("the host is not a valid mongodb:// connection string")
		}

		if u.User != nil {
			return "", errors.New("put the account in username and password, not in the connection string")
		}
	} else {
		if strings.ContainsAny(host, "/?@") {
			return "", errors.New("the host takes host names, or a mongodb:// connection string")
		}

		hosts := strings.Split(host, ",")
		for i, h := range hosts {
			h = strings.TrimSpace(h)
			if _, _, err := net.SplitHostPort(h); err != nil && c.Options["srv"] != "true" {
				port := c.Port
				if port == 0 {
					port = 27017
				}

				h = net.JoinHostPort(h, strconv.Itoa(port))
			}

			hosts[i] = h
		}

		u = &url.URL{Scheme: "mongodb", Host: strings.Join(hosts, ","), Path: "/"}
		if c.Options["srv"] == "true" {
			u.Scheme = "mongodb+srv"
		}
	}

	// Options written in a connection string as the host pass the same
	// check as the extra parameters.
	q := url.Values{}
	for k, v := range u.Query() {
		if !mongoParams[strings.ToLower(k)] {
			return "", fmt.Errorf("the connection string option %q is not allowed; TLS and the account are set by the connection's own fields", k)
		}

		q[k] = v
	}

	// A query needs a path before it: mongodb://a,b/?replicaSet=rs0.
	if u.Path == "" {
		u.Path = "/"
	}

	if p := strings.TrimSpace(c.Options["params"]); p != "" {
		// One name=value a line, as the form takes them, or joined with &.
		p = strings.NewReplacer("\r\n", "&", "\n", "&").Replace(strings.TrimPrefix(p, "?"))

		extra, err := url.ParseQuery(p)
		if err != nil {
			return "", errors.New("the extra parameters must be written as name=value, one a line")
		}

		for k, v := range extra {
			if strings.EqualFold(k, "username") || strings.EqualFold(k, "password") {
				return "", errors.New("put the account in username and password, not in the parameters")
			}

			if !mongoParams[strings.ToLower(k)] {
				return "", fmt.Errorf("the parameter %q is not allowed; TLS and the account are set by the connection's own fields", k)
			}

			q[k] = v
		}
	}

	u.RawQuery = q.Encode()

	return u.String(), nil
}

type mongoStore struct {
	client   *mongo.Client
	done     func()
	database string
	userCred bool
}

var mongoClients = newClients(func(c *mongo.Client) {
	ctx, cancel := closeContext()
	defer cancel()

	_ = c.Disconnect(ctx)
})

func openMongo(c *store.Connection, password string) (DocumentStore, error) {
	uri, err := mongoURI(c)
	if err != nil {
		return nil, err
	}

	key := clientKey(c.ID, uri, c.Username, password, c.Options["ssl"], c.ProxyURL, strconv.Itoa(c.Limits.MaxOpen), strconv.Itoa(c.Limits.MaxIdleTimeSec))

	client, done, err := mongoClients.get(key, func() (*mongo.Client, error) { return newMongoClient(c, uri, password) })
	if err != nil {
		return nil, err
	}

	return &mongoStore{client: client, done: done, database: c.Database, userCred: c.UserCredentials}, nil
}

func newMongoClient(c *store.Connection, uri, password string) (*mongo.Client, error) {
	opts := options.Client().ApplyURI(uri).
		SetAppName("dataport").
		SetConnectTimeout(10 * time.Second).
		SetServerSelectionTimeout(10 * time.Second).
		SetMaxPoolSize(10)

	if c.Limits.MaxOpen > 0 {
		opts.SetMaxPoolSize(uint64(c.Limits.MaxOpen))
	}

	if c.Limits.MaxIdleTimeSec > 0 {
		opts.SetMaxConnIdleTime(time.Duration(c.Limits.MaxIdleTimeSec) * time.Second)
	}

	switch c.Options["ssl"] {
	case "true":
		opts.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	case "skip-verify":
		opts.SetTLSConfig(&tls.Config{InsecureSkipVerify: true}) //nolint:gosec // admin opt-in
	}

	if c.Username != "" {
		cred := options.Credential{}
		if opts.Auth != nil {
			cred = *opts.Auth
		}

		cred.Username, cred.Password, cred.PasswordSet = c.Username, password, password != ""

		// An authSource alone in the parameters is not a credential to the
		// driver, so it is read from the connection string here.
		if cred.AuthSource == "" {
			cred.AuthSource = authSource(uri)
		}

		opts.SetAuth(cred)
	}

	dial, err := engine.Dialer(c)
	if err != nil {
		return nil, err
	}

	if dial != nil {
		opts.SetDialer(mongoDialer(dial))
	}

	// Connect starts the client without reaching the server.
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, &engine.ConnError{Err: fmt.Errorf("mongodb; %w", err), UserCredentials: c.UserCredentials}
	}

	return client, nil
}

// authSource is the authSource of a connection string, or admin.
func authSource(uri string) string {
	if u, err := url.Parse(uri); err == nil {
		for k, v := range u.Query() {
			if strings.EqualFold(k, "authSource") && len(v) > 0 && v[0] != "" {
				return v[0]
			}
		}
	}

	return "admin"
}

type mongoDialer engine.DialFunc

func (d mongoDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

// hostCodes are server errors whose messages may carry a host: shard and
// replica set failures seen through mongos.
var hostCodes = []int{6, 7, 89, 91, 133, 189, 9001, 11600, 11601, 11602}

// fail turns a driver error into what the server shows: a refusal by the
// database keeps its message, which names no host; failing to reach it is
// a ConnError.
func (m *mongoStore) fail(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	auth := strings.Contains(err.Error(), "auth error") || strings.Contains(err.Error(), "AuthenticationFailed")

	var (
		se  mongo.ServerError
		sel topology.ServerSelectionError
	)

	switch {
	case auth, mongo.IsNetworkError(err), mongo.IsTimeout(err), errors.As(err, &sel):
		return &engine.ConnError{Err: fmt.Errorf("mongodb; %w", err), Auth: auth, UserCredentials: m.userCred}
	case errors.As(err, &se):
		// A router's errors about its shards may name their hosts.
		for _, code := range hostCodes {
			if se.HasErrorCode(code) {
				return &engine.ConnError{Err: fmt.Errorf("mongodb; %w", err), UserCredentials: m.userCred}
			}
		}
	}

	// The server's refusals, and the driver's own about a document it would
	// not send, are the user's to fix.
	return refused("%s", err.Error())
}

func (m *mongoStore) Close() { m.done() }

func (m *mongoStore) coll(ref DocRef) (*mongo.Collection, error) {
	db := ref.Database
	if db == "" {
		db = m.database
	}

	if db == "" {
		return nil, fmt.Errorf("%w: database is required", ErrBadRequest)
	}

	return m.client.Database(db).Collection(ref.Collection), nil
}

func (m *mongoStore) Ping(ctx context.Context) error {
	db := m.database
	if db == "" {
		db = "admin"
	}

	return m.fail(ctx, m.client.Database(db).RunCommand(ctx, bson.D{{Key: "ping", Value: 1}}).Err())
}

func (m *mongoStore) Collections(ctx context.Context) ([]DocCollection, error) {
	dbs := []string{m.database}

	if m.database == "" {
		names, err := m.client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetAuthorizedDatabases(true))
		if err != nil {
			return nil, m.fail(ctx, err)
		}

		dbs = names
	}

	out := []DocCollection{}

	for _, db := range dbs {
		specs, err := m.client.Database(db).ListCollectionSpecifications(ctx, bson.D{}, options.ListCollections().SetAuthorizedCollections(true))

		// An account that may not list one database's collections still
		// sees the others; Unauthorized is code 13.
		var se mongo.ServerError
		if err != nil && len(dbs) > 1 && errors.As(err, &se) && se.HasErrorCode(13) {
			continue
		}

		if err != nil {
			return nil, m.fail(ctx, err)
		}

		for i := range specs {
			if strings.HasPrefix(specs[i].Name, "system.") {
				continue
			}

			out = append(out, DocCollection{Database: db, Name: specs[i].Name, Type: specs[i].Type})
		}
	}

	slices.SortFunc(out, func(a, b DocCollection) int {
		if c := strings.Compare(a.Database, b.Database); c != 0 {
			return c
		}

		return strings.Compare(a.Name, b.Name)
	})

	return out, nil
}

// sampleSize is how many documents Collection reads to list the fields.
const sampleSize = 100

func (m *mongoStore) Collection(ctx context.Context, ref DocRef) (*DocCollection, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	specs, err := coll.Database().ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: ref.Collection}})
	if err != nil {
		return nil, m.fail(ctx, err)
	}

	if len(specs) == 0 {
		return nil, refused("collection %s does not exist", ref)
	}

	out := &DocCollection{Database: coll.Database().Name(), Name: ref.Collection, Type: specs[0].Type}

	// A view has neither a count of its own nor indexes.
	if out.Type != "view" {
		if n, err := coll.EstimatedDocumentCount(ctx); err == nil {
			out.Documents = &n
		}

		if idx, err := coll.Indexes().ListSpecifications(ctx); err == nil {
			for _, ix := range idx {
				keys, _ := extJSON(ix.KeysDocument)
				out.Indexes = append(out.Indexes, DocIndex{Name: ix.Name, Keys: keys, Unique: ix.Unique != nil && *ix.Unique})
			}
		}
	}

	cur, err := coll.Aggregate(ctx, mongo.Pipeline{{{Key: "$sample", Value: bson.D{{Key: "size", Value: sampleSize}}}}})
	if err != nil {
		return nil, m.fail(ctx, err)
	}
	defer func() { _ = cur.Close(ctx) }()

	types := map[string][]string{}
	order := []string{}

	for cur.Next(ctx) {
		elems, err := cur.Current.Elements()
		if err != nil {
			continue
		}

		for _, e := range elems {
			k, t := e.Key(), typeAlias(e.Value().Type)
			if _, ok := types[k]; !ok {
				order = append(order, k)
			}

			if !slices.Contains(types[k], t) {
				types[k] = append(types[k], t)
			}
		}
	}

	if err := cur.Err(); err != nil {
		return nil, m.fail(ctx, err)
	}

	slices.SortStableFunc(order, func(a, b string) int {
		// _id first, the rest by name.
		switch {
		case a == "_id":
			return -1
		case b == "_id":
			return 1
		}

		return strings.Compare(a, b)
	})

	for _, k := range order {
		out.Fields = append(out.Fields, DocField{Name: k, Types: types[k]})
	}

	return out, nil
}

// typeAlias is the name $type takes for a BSON type.
func typeAlias(t bson.Type) string {
	switch t {
	case bson.TypeDouble:
		return "double"
	case bson.TypeString:
		return "string"
	case bson.TypeEmbeddedDocument:
		return "object"
	case bson.TypeArray:
		return "array"
	case bson.TypeBinary:
		return "binData"
	case bson.TypeObjectID:
		return "objectId"
	case bson.TypeBoolean:
		return "bool"
	case bson.TypeDateTime:
		return "date"
	case bson.TypeNull:
		return "null"
	case bson.TypeRegex:
		return "regex"
	case bson.TypeInt32:
		return "int"
	case bson.TypeTimestamp:
		return "timestamp"
	case bson.TypeInt64:
		return "long"
	case bson.TypeDecimal128:
		return "decimal"
	}

	return t.String()
}

func (m *mongoStore) Find(ctx context.Context, ref DocRef, req FindRequest) (*FindResult, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	filter, err := bsonDoc("filter", req.Filter)
	if err != nil {
		return nil, err
	}

	// The cursor is the documents to skip.
	var skip int64
	if req.Cursor != "" {
		if skip, err = strconv.ParseInt(req.Cursor, 10, 64); err != nil || skip < 0 {
			return nil, fmt.Errorf("%w: bad cursor", ErrBadRequest)
		}
	}

	// One more than asked tells whether a next page follows.
	opts := options.Find().SetLimit(int64(req.Limit) + 1).SetSkip(skip)

	if p := filterOf(req.Projection); p != nil {
		d, err := bsonDoc("projection", p)
		if err != nil {
			return nil, err
		}

		opts.SetProjection(d)
	}

	if s := filterOf(req.Sort); s != nil {
		d, err := bsonDoc("sort", s)
		if err != nil {
			return nil, err
		}

		opts.SetSort(d)
	}

	cur, err := coll.Find(ctx, filter, opts)
	if err != nil {
		return nil, m.fail(ctx, err)
	}

	docs, err := m.read(ctx, cur, req.Limit+1)
	if err != nil {
		return nil, err
	}

	res := &FindResult{Documents: docs}

	if len(docs) > req.Limit {
		res.Documents = docs[:req.Limit]
		res.Next = strconv.FormatInt(skip+int64(req.Limit), 10)
	}

	return res, nil
}

func (m *mongoStore) Count(ctx context.Context, ref DocRef, filter json.RawMessage) (int64, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return 0, err
	}

	f, err := bsonDoc("filter", filter)
	if err != nil {
		return 0, err
	}

	n, err := coll.CountDocuments(ctx, f)

	return n, m.fail(ctx, err)
}

func (m *mongoStore) Aggregate(ctx context.Context, ref DocRef, pipeline json.RawMessage, limit int) ([]json.RawMessage, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	stages, err := bsonArray("pipeline", pipeline)
	if err != nil {
		return nil, err
	}

	if limit > 0 {
		stages = append(stages, bson.D{{Key: "$limit", Value: limit}})
	}

	cur, err := coll.Aggregate(ctx, stages)
	if err != nil {
		return nil, m.fail(ctx, err)
	}

	return m.read(ctx, cur, MaxLimit)
}

func (m *mongoStore) Insert(ctx context.Context, ref DocRef, docs []json.RawMessage) (*WriteResult, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	list := make([]any, len(docs))

	for i, d := range docs {
		if list[i], err = bsonDoc(fmt.Sprintf("document %d", i+1), d); err != nil {
			return nil, err
		}
	}

	res, err := coll.InsertMany(ctx, list)
	if err != nil {
		return nil, m.fail(ctx, err)
	}

	out := &WriteResult{}

	for _, id := range res.InsertedIDs {
		v, err := extJSONValue(id)
		if err != nil {
			return nil, err
		}

		out.InsertedIDs = append(out.InsertedIDs, v)
	}

	return out, nil
}

func (m *mongoStore) Update(ctx context.Context, ref DocRef, req UpdateRequest) (*WriteResult, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	filter, err := bsonDoc("filter", req.Filter)
	if err != nil {
		return nil, err
	}

	var res *mongo.UpdateResult

	switch {
	case filterOf(req.Replace) != nil:
		doc, err := bsonDoc("replacement", req.Replace)
		if err != nil {
			return nil, err
		}

		res, err = coll.ReplaceOne(ctx, filter, doc)
		if err != nil {
			return nil, m.fail(ctx, err)
		}
	default:
		update, err := bsonUpdate(req.Update)
		if err != nil {
			return nil, err
		}

		if req.Many {
			res, err = coll.UpdateMany(ctx, filter, update)
		} else {
			res, err = coll.UpdateOne(ctx, filter, update)
		}

		if err != nil {
			return nil, m.fail(ctx, err)
		}
	}

	return &WriteResult{Matched: res.MatchedCount, Modified: res.ModifiedCount}, nil
}

func (m *mongoStore) Delete(ctx context.Context, ref DocRef, filter json.RawMessage, many bool) (*WriteResult, error) {
	coll, err := m.coll(ref)
	if err != nil {
		return nil, err
	}

	f, err := bsonDoc("filter", filter)
	if err != nil {
		return nil, err
	}

	var res *mongo.DeleteResult
	if many {
		res, err = coll.DeleteMany(ctx, f)
	} else {
		res, err = coll.DeleteOne(ctx, f)
	}

	if err != nil {
		return nil, m.fail(ctx, err)
	}

	return &WriteResult{Deleted: res.DeletedCount}, nil
}

// read reads up to limit documents of cur as Extended JSON.
func (m *mongoStore) read(ctx context.Context, cur *mongo.Cursor, limit int) ([]json.RawMessage, error) {
	defer func() { _ = cur.Close(ctx) }()

	out := []json.RawMessage{}

	for len(out) < limit && cur.Next(ctx) {
		d, err := extJSON(cur.Current)
		if err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, m.fail(ctx, cur.Err())
}

// ////////////////////////////////////////////
// Extended JSON

// extJSON writes v in relaxed Extended JSON, except for the numbers that
// would come back as another type: a 64-bit integer (read back as 32-bit
// when small, and cut by JavaScript when beyond 2^53) and a whole double
// (read back as an integer once JavaScript drops its ".0") keep their
// $numberLong and $numberDouble forms.
func extJSON(v any) (json.RawMessage, error) {
	if raw, ok := v.(bson.Raw); ok {
		var d bson.D
		if err := bson.Unmarshal(raw, &d); err != nil {
			return nil, err
		}

		v = d
	}

	b, err := bson.MarshalExtJSON(typedNumbers(v), false, false)

	return json.RawMessage(b), err
}

func typedNumbers(v any) any {
	switch t := v.(type) {
	case bson.D:
		out := make(bson.D, len(t))
		for i, e := range t {
			out[i] = bson.E{Key: e.Key, Value: typedNumbers(e.Value)}
		}

		return out
	case bson.A:
		out := make(bson.A, len(t))
		for i, e := range t {
			out[i] = typedNumbers(e)
		}

		return out
	case int64:
		return bson.D{{Key: "$numberLong", Value: strconv.FormatInt(t, 10)}}
	case float64:
		if t == math.Trunc(t) && !math.IsInf(t, 0) {
			return bson.D{{Key: "$numberDouble", Value: strconv.FormatFloat(t, 'f', 1, 64)}}
		}
	}

	return v
}

// extJSONValue writes a single value, which Extended JSON only takes
// inside a document.
func extJSONValue(v any) (json.RawMessage, error) {
	b, err := extJSON(bson.D{{Key: "v", Value: v}})
	if err != nil {
		return nil, err
	}

	var w struct {
		V json.RawMessage `json:"v"`
	}

	err = json.Unmarshal(b, &w)

	return w.V, err
}

// bsonDoc reads a JSON object in Extended JSON; nil is an empty one.
func bsonDoc(name string, v json.RawMessage) (bson.D, error) {
	d := bson.D{}
	if filterOf(v) == nil {
		return d, nil
	}

	if err := bson.UnmarshalExtJSON(v, false, &d); err != nil {
		return nil, fmt.Errorf("%w: %s is not a valid document: %v", ErrBadRequest, name, err) //nolint:errorlint // one wrapped error
	}

	return d, nil
}

// bsonArray reads a JSON array of objects in Extended JSON.
func bsonArray(name string, v json.RawMessage) ([]bson.D, error) {
	var raw []json.RawMessage
	if json.Unmarshal(v, &raw) != nil {
		return nil, fmt.Errorf("%w: %s must be an array of objects", ErrBadRequest, name)
	}

	out := make([]bson.D, len(raw))

	for i, r := range raw {
		d, err := bsonDoc(fmt.Sprintf("%s stage %d", name, i+1), r)
		if err != nil {
			return nil, err
		}

		out[i] = d
	}

	return out, nil
}

// bsonUpdate reads an update document or an update pipeline.
func bsonUpdate(v json.RawMessage) (any, error) {
	if t := strings.TrimSpace(string(v)); strings.HasPrefix(t, "[") {
		return bsonArray("update", v)
	}

	return bsonDoc("update", v)
}

// ExportDocuments streams every document a find or a pipeline returns.
func (m *mongoStore) ExportDocuments(ctx context.Context, req ExportDocuments, fn func(doc json.RawMessage) error) error {
	if strings.TrimSpace(req.Statement) != "" {
		return fmt.Errorf("%w: MongoDB runs no statements; export with a filter or a pipeline", ErrBadRequest)
	}

	coll, err := m.coll(req.Ref)
	if err != nil {
		return err
	}

	var cur *mongo.Cursor

	if filterOf(req.Pipeline) != nil {
		stages, err := bsonArray("pipeline", req.Pipeline)
		if err != nil {
			return err
		}

		if cur, err = coll.Aggregate(ctx, stages, options.Aggregate().SetAllowDiskUse(true)); err != nil {
			return m.fail(ctx, err)
		}
	} else {
		filter, err := bsonDoc("filter", req.Filter)
		if err != nil {
			return err
		}

		opts := options.Find()

		if p := filterOf(req.Projection); p != nil {
			d, err := bsonDoc("projection", p)
			if err != nil {
				return err
			}

			opts.SetProjection(d)
		}

		if s := filterOf(req.Sort); s != nil {
			d, err := bsonDoc("sort", s)
			if err != nil {
				return err
			}

			opts.SetSort(d)
		}

		if cur, err = coll.Find(ctx, filter, opts); err != nil {
			return m.fail(ctx, err)
		}
	}

	defer func() { _ = cur.Close(ctx) }()

	for cur.Next(ctx) {
		d, err := extJSON(cur.Current)
		if err != nil {
			return err
		}

		if err := fn(d); err != nil {
			return err
		}
	}

	return m.fail(ctx, cur.Err())
}
