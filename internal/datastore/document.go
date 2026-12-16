package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// DocumentType is a document database type, such as MongoDB.
type DocumentType struct {
	Type        string
	DefaultPort int
	// HostOptional is set for cloud services with a fixed address.
	HostOptional bool
	// Params is set when the "params" option takes extra driver parameters.
	Params bool
	Check  func(c *store.Connection) error
	// Open returns a client for c, whose proxy is decrypted.
	Open func(c *store.Connection, password string) (DocumentStore, error)
}

var documentTypes = map[string]DocumentType{}

// RegisterDocument adds a document database type.
func RegisterDocument(t DocumentType) {
	documentTypes[t.Type] = t

	engine.RegisterExternal(engine.External{
		Type: t.Type, Kind: engine.KindDocument, DefaultPort: t.DefaultPort, HostOptional: t.HostOptional, Params: t.Params, Check: t.Check,
		Test: func(ctx context.Context, c *store.Connection, password string) error {
			d, err := t.Open(c, password)
			if err != nil {
				return err
			}
			defer d.Close()

			return d.Ping(ctx)
		},
	})
}

// OpenDocument returns a client for a document database connection, whose
// proxy is decrypted.
func OpenDocument(c *store.Connection, password string) (DocumentStore, error) {
	t, ok := documentTypes[c.DBType]
	if !ok {
		return nil, fmt.Errorf("%s is not a document database", c.DBType)
	}

	return t.Open(c, password)
}

// DocumentStore is what the document workspace and the agents' tools use.
// Documents, filters, sorts and updates are JSON in the database's own form;
// for MongoDB that is Extended JSON, so ObjectIds and dates keep their type
// when a document is read, edited and written back.
type DocumentStore interface {
	// Ping reaches the database once.
	Ping(ctx context.Context) error
	// Close lets go of the client when the request is done.
	Close()
	Collections(ctx context.Context) ([]DocCollection, error)
	Collection(ctx context.Context, ref DocRef) (*DocCollection, error)
	Find(ctx context.Context, ref DocRef, req FindRequest) (*FindResult, error)
	Count(ctx context.Context, ref DocRef, filter json.RawMessage) (int64, error)
	// Aggregate runs a pipeline, ending it with a $limit stage when limit
	// is above 0; CheckPipeline tells the pipelines that write.
	Aggregate(ctx context.Context, ref DocRef, pipeline json.RawMessage, limit int) ([]json.RawMessage, error)
	Insert(ctx context.Context, ref DocRef, docs []json.RawMessage) (*WriteResult, error)
	Update(ctx context.Context, ref DocRef, req UpdateRequest) (*WriteResult, error)
	Delete(ctx context.Context, ref DocRef, filter json.RawMessage, many bool) (*WriteResult, error)
}

// StatementStore is a document database that also runs statements in a
// query language of its own, such as DynamoDB's PartiQL.
type StatementStore interface {
	Statement(ctx context.Context, req StatementRequest) (*FindResult, error)
	// StatementWrites tells whether a statement may change data.
	StatementWrites(statement string) bool
}

type StatementRequest struct {
	Statement string `json:"statement"`
	// Cursor is the Next of the previous page; empty starts at the first.
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit"`
}

// CheckStatement reports what is wrong with a statement before it is sent.
func CheckStatement(req *StatementRequest) error {
	req.Limit = clampLimit(req.Limit, 50)

	if strings.TrimSpace(req.Statement) == "" || len(req.Statement) > 1<<20 {
		return fmt.Errorf("%w: statement is required", ErrBadRequest)
	}

	if len(req.Cursor) > 4096 {
		return fmt.Errorf("%w: bad cursor", ErrBadRequest)
	}

	return nil
}

// ErrNoStatements is returned for a statement on a database without a
// query language.
var ErrNoStatements = fmt.Errorf("%w: this database runs no statements", ErrBadRequest)

// DocRef names a collection; Database is empty where the database has none.
type DocRef struct {
	Database   string `json:"database"`
	Collection string `json:"collection"`
}

func (r DocRef) String() string {
	if r.Database == "" {
		return r.Collection
	}

	return r.Database + "." + r.Collection
}

type DocCollection struct {
	Database string `json:"database"`
	Name     string `json:"name"`
	// Type is collection, view or timeseries.
	Type string `json:"type,omitempty"`
	// The fields below are filled in by Collection, not by Collections.
	Documents *int64     `json:"documents,omitempty"`
	Indexes   []DocIndex `json:"indexes,omitempty"`
	// Fields are the top-level fields of a sample of documents with the
	// types seen, for writing filters.
	Fields []DocField `json:"fields,omitempty"`
}

type DocIndex struct {
	Name   string          `json:"name"`
	Keys   json.RawMessage `json:"keys"`
	Unique bool            `json:"unique,omitempty"`
}

type DocField struct {
	Name  string   `json:"name"`
	Types []string `json:"types"`
}

type FindRequest struct {
	Filter     json.RawMessage `json:"filter,omitempty"`
	Projection json.RawMessage `json:"projection,omitempty"`
	Sort       json.RawMessage `json:"sort,omitempty"`
	Limit      int             `json:"limit"`
	// Cursor is the Next of the previous page; empty starts at the first.
	Cursor string `json:"cursor,omitempty"`
}

type FindResult struct {
	Documents []json.RawMessage `json:"documents"`
	// Next is the cursor of the following page; empty after the last.
	Next string `json:"next"`
}

// UpdateRequest changes the documents Filter matches: with Update, an
// update document or pipeline; with Replace, a whole new document for the
// first match.
type UpdateRequest struct {
	Filter  json.RawMessage `json:"filter"`
	Update  json.RawMessage `json:"update,omitempty"`
	Replace json.RawMessage `json:"replace,omitempty"`
	// Many changes every match instead of the first.
	Many bool `json:"many,omitempty"`
}

type WriteResult struct {
	InsertedIDs []json.RawMessage `json:"inserted_ids,omitempty"`
	Matched     int64             `json:"matched"`
	Modified    int64             `json:"modified"`
	Deleted     int64             `json:"deleted"`
}

// MaxDocuments bounds the documents one insert writes.
const MaxDocuments = 1000

// CheckRef reports a missing or overlong name.
func CheckRef(r DocRef) error {
	if strings.TrimSpace(r.Collection) == "" || len(r.Collection) > 255 || len(r.Database) > 255 {
		return fmt.Errorf("%w: collection name is required", ErrBadRequest)
	}

	return nil
}

// CheckFind reports what is wrong with a find before it is sent.
func CheckFind(req *FindRequest) error {
	req.Limit = clampLimit(req.Limit, 50)

	if len(req.Cursor) > 4096 {
		return fmt.Errorf("%w: bad cursor", ErrBadRequest)
	}

	// A filter is an object, or an expression string where the database
	// takes one (DynamoDB's PartiQL conditions).
	if err := CheckFilter(req.Filter); err != nil {
		return err
	}

	for _, f := range []struct {
		name string
		v    json.RawMessage
	}{{"projection", req.Projection}, {"sort", req.Sort}} {
		if err := checkObject(f.name, f.v, true); err != nil {
			return err
		}
	}

	return nil
}

// CheckDocuments reports what is wrong with documents to insert.
func CheckDocuments(docs []json.RawMessage) error {
	if len(docs) == 0 || len(docs) > MaxDocuments {
		return fmt.Errorf("%w: write 1 to %d documents at a time", ErrBadRequest, MaxDocuments)
	}

	for i, d := range docs {
		if err := checkObject(fmt.Sprintf("document %d", i+1), d, false); err != nil {
			return err
		}
	}

	return nil
}

// CheckUpdate reports what is wrong with an update. An update of many
// documents needs a filter: one that matches every document is written out,
// so it is not sent by mistake.
func CheckUpdate(req *UpdateRequest) error {
	hasUpdate, hasReplace := filterOf(req.Update) != nil, filterOf(req.Replace) != nil

	switch {
	case hasUpdate == hasReplace:
		return fmt.Errorf("%w: give an update or a replacement document", ErrBadRequest)
	case hasReplace && req.Many:
		return fmt.Errorf("%w: a replacement changes one document", ErrBadRequest)
	}

	if err := checkObject("filter", req.Filter, false); err != nil {
		return err
	}

	if req.Many && emptyObject(req.Filter) {
		return fmt.Errorf("%w: give a filter; to change every document, match them all with {\"_id\": {\"$exists\": true}}", ErrBadRequest)
	}

	if hasReplace {
		if err := checkObject("replacement", req.Replace, false); err != nil {
			return err
		}

		var m map[string]json.RawMessage
		_ = json.Unmarshal(req.Replace, &m)

		for k := range m {
			if strings.HasPrefix(k, "$") {
				return fmt.Errorf("%w: a replacement is a whole document; %s is an update operator", ErrBadRequest, k)
			}
		}

		return nil
	}

	var v any
	if json.Unmarshal(req.Update, &v) != nil {
		return fmt.Errorf("%w: the update is not valid JSON", ErrBadRequest)
	}

	operators := func(m map[string]any) bool {
		if len(m) == 0 {
			return false
		}

		for k := range m {
			if !strings.HasPrefix(k, "$") {
				return false
			}
		}

		return true
	}

	switch u := v.(type) {
	case map[string]any:
		if operators(u) {
			return nil
		}
	case []any:
		ok := len(u) > 0

		for _, st := range u {
			if m, isMap := st.(map[string]any); !isMap || len(m) != 1 || !operators(m) {
				ok = false
			}
		}

		if ok {
			return nil
		}
	}

	return fmt.Errorf("%w: the update must be an object of update operators, such as {\"$set\": {…}}, or a pipeline of stages", ErrBadRequest)
}

// CheckDocDelete reports what is wrong with a delete; as with updates,
// deleting many needs a filter.
func CheckDocDelete(filter json.RawMessage, many bool) error {
	if err := checkObject("filter", filter, false); err != nil {
		return err
	}

	if many && emptyObject(filter) {
		return fmt.Errorf("%w: give a filter; to delete every document, match them all with {\"_id\": {\"$exists\": true}}", ErrBadRequest)
	}

	return nil
}

// ReplacesCollection tells a pipeline with $out, which creates or replaces
// a whole collection: a schema change rather than a write of documents.
func ReplacesCollection(pipeline json.RawMessage) bool {
	var stages []map[string]json.RawMessage
	_ = json.Unmarshal(pipeline, &stages)

	for _, st := range stages {
		if _, ok := st["$out"]; ok {
			return true
		}
	}

	return false
}

// CheckPipeline reports what is wrong with an aggregation pipeline and
// tells whether it writes, with $out or $merge.
func CheckPipeline(pipeline json.RawMessage) (writes bool, err error) {
	var stages []map[string]json.RawMessage
	if json.Unmarshal(pipeline, &stages) != nil {
		return false, fmt.Errorf("%w: the pipeline must be an array of stage objects", ErrBadRequest)
	}

	for i, st := range stages {
		if len(st) != 1 {
			return false, fmt.Errorf("%w: stage %d must have exactly one operator", ErrBadRequest, i+1)
		}

		for k := range st {
			if k == "$out" || k == "$merge" {
				writes = true
			}
		}
	}

	return writes, nil
}

// checkObject reports a value that is not a JSON object; optional ones may
// be left out.
func checkObject(name string, v json.RawMessage, optional bool) error {
	if filterOf(v) == nil {
		if optional {
			return nil
		}

		return fmt.Errorf("%w: %s is required", ErrBadRequest, name)
	}

	var m map[string]any
	if json.Unmarshal(v, &m) != nil {
		return fmt.Errorf("%w: %s must be a JSON object", ErrBadRequest, name)
	}

	return nil
}

func emptyObject(v json.RawMessage) bool {
	var m map[string]any

	return json.Unmarshal(v, &m) == nil && len(m) == 0
}
