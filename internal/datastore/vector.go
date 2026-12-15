// Package datastore serves the databases that do not speak SQL, such as
// vector stores. Each type registers itself with the engine as an external
// database, so its connections share the connection settings, sharing and
// access rules of the SQL ones, and opens a client of its kind here.
package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// ErrBadRequest is a request the store refused as malformed, which the user
// can fix; other errors may name the host.
var ErrBadRequest = errors.New("bad request")

// VectorType is a vector database type.
type VectorType struct {
	Type        string
	DefaultPort int
	// HostOptional is set for cloud services with a fixed address.
	HostOptional bool
	Check        func(c *store.Connection) error
	// Open returns a client for c, whose proxy is decrypted.
	Open func(c *store.Connection, password string) (VectorStore, error)
}

var vectorTypes = map[string]VectorType{}

// RegisterVector adds a vector database type.
func RegisterVector(t VectorType) {
	vectorTypes[t.Type] = t

	engine.RegisterExternal(engine.External{
		Type: t.Type, Kind: engine.KindVector, DefaultPort: t.DefaultPort, HostOptional: t.HostOptional, Check: t.Check,
		Test: func(ctx context.Context, c *store.Connection, password string) error {
			v, err := t.Open(c, password)
			if err != nil {
				return err
			}

			_, err = v.Collections(ctx)

			return err
		},
	})
}

// OpenVector returns a client for a vector database connection, whose proxy
// is decrypted.
func OpenVector(c *store.Connection, password string) (VectorStore, error) {
	t, ok := vectorTypes[c.DBType]
	if !ok {
		return nil, fmt.Errorf("%s is not a vector database", c.DBType)
	}

	return t.Open(c, password)
}

// VectorStore is what the vector workspace and the agents' tools use.
// Filters are in the store's own JSON form; the clients pass them through.
type VectorStore interface {
	Collections(ctx context.Context) ([]Collection, error)
	Collection(ctx context.Context, name string) (*Collection, error)
	Scroll(ctx context.Context, collection string, req ScrollRequest) (*ScrollResult, error)
	Search(ctx context.Context, collection string, req SearchRequest) ([]Point, error)
	Count(ctx context.Context, collection string, filter json.RawMessage) (int64, error)
	Upsert(ctx context.Context, collection string, points []Point) error
	// Delete removes the points with ids, or those filter matches.
	Delete(ctx context.Context, collection string, ids []any, filter json.RawMessage) error
}

type Collection struct {
	Name string `json:"name"`
	// The fields below are filled in by Collection, not by Collections.
	Status  string         `json:"status,omitempty"`
	Points  *int64         `json:"points,omitempty"`
	Vectors []VectorParams `json:"vectors,omitempty"`
	// Payload lists the indexed payload fields and their types.
	Payload []PayloadField `json:"payload,omitempty"`
}

type VectorParams struct {
	// Name is empty for the single unnamed vector of a collection.
	Name     string `json:"name"`
	Size     int    `json:"size"`
	Distance string `json:"distance"`
	// Sparse vectors have no fixed size.
	Sparse bool `json:"sparse,omitempty"`
}

type PayloadField struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type Point struct {
	ID      any            `json:"id"`
	Payload map[string]any `json:"payload,omitempty"`
	// Vector is a list of numbers, or a map of them by vector name.
	Vector any      `json:"vector,omitempty"`
	Score  *float64 `json:"score,omitempty"`
}

type ScrollRequest struct {
	Filter json.RawMessage `json:"filter,omitempty"`
	Limit  int             `json:"limit"`
	// Offset is the Next of the previous page; nil starts at the first.
	Offset      any  `json:"offset,omitempty"`
	WithVectors bool `json:"with_vectors,omitempty"`
}

type ScrollResult struct {
	Points []Point `json:"points"`
	// Next is the offset of the following page; nil after the last.
	Next any `json:"next"`
}

// SearchRequest finds the points nearest to Vector, or to the point ID.
type SearchRequest struct {
	Vector []float64 `json:"vector,omitempty"`
	ID     any       `json:"id,omitempty"`
	// Using names the vector of a collection with several.
	Using          string          `json:"using,omitempty"`
	Filter         json.RawMessage `json:"filter,omitempty"`
	Limit          int             `json:"limit"`
	ScoreThreshold *float64        `json:"score_threshold,omitempty"`
	WithVectors    bool            `json:"with_vectors,omitempty"`
}

// Limits of one request.
const (
	MaxLimit  = 1000
	MaxPoints = 1000
)

// CheckSearch reports what is wrong with a search before it is sent.
func CheckSearch(req *SearchRequest) error {
	switch {
	case len(req.Vector) == 0 && req.ID == nil:
		return fmt.Errorf("%w: give a vector or a point id", ErrBadRequest)
	case len(req.Vector) > 0 && req.ID != nil:
		return fmt.Errorf("%w: give a vector or a point id, not both", ErrBadRequest)
	}

	req.Limit = clampLimit(req.Limit, 10)

	return CheckFilter(req.Filter)
}

// CheckScroll reports what is wrong with a scroll before it is sent.
func CheckScroll(req *ScrollRequest) error {
	req.Limit = clampLimit(req.Limit, 50)

	return CheckFilter(req.Filter)
}

// CheckPoints reports what is wrong with points to write.
func CheckPoints(points []Point) error {
	if len(points) == 0 || len(points) > MaxPoints {
		return fmt.Errorf("%w: write 1 to %d points at a time", ErrBadRequest, MaxPoints)
	}

	for i, p := range points {
		if err := checkID(p.ID); err != nil {
			return fmt.Errorf("point %d: %w", i+1, err)
		}

		if p.Vector == nil {
			return fmt.Errorf("%w: point %d has no vector", ErrBadRequest, i+1)
		}
	}

	return nil
}

// CheckDelete reports what is wrong with a delete.
func CheckDelete(ids []any, filter json.RawMessage) error {
	hasFilter := len(filter) > 0 && string(filter) != "null"

	switch {
	case len(ids) == 0 && !hasFilter:
		return fmt.Errorf("%w: give point ids or a filter", ErrBadRequest)
	case len(ids) > 0 && hasFilter:
		return fmt.Errorf("%w: give point ids or a filter, not both", ErrBadRequest)
	case len(ids) > MaxPoints:
		return fmt.Errorf("%w: delete at most %d points by id", ErrBadRequest, MaxPoints)
	}

	for _, id := range ids {
		if err := checkID(id); err != nil {
			return err
		}
	}

	return CheckFilter(filter)
}

// checkID accepts the ids JSON gives: whole numbers and strings.
func checkID(id any) error {
	switch v := id.(type) {
	case string:
		if v != "" {
			return nil
		}
	case float64:
		if v >= 0 && v == float64(uint64(v)) {
			return nil
		}
	case json.Number, int, int64, uint64:
		return nil
	}

	return fmt.Errorf("%w: a point id is an unsigned integer or a UUID string", ErrBadRequest)
}

// CheckFilter reports a filter that is neither a JSON object nor a string
// expression; each database then checks the form it takes.
func CheckFilter(f json.RawMessage) error {
	if filterOf(f) == nil {
		return nil
	}

	var v any
	if err := json.Unmarshal(f, &v); err != nil {
		return fmt.Errorf("%w: the filter is not valid JSON", ErrBadRequest)
	}

	switch v.(type) {
	case map[string]any, string:
		return nil
	}

	return fmt.Errorf("%w: the filter must be a JSON object or an expression string", ErrBadRequest)
}

func clampLimit(n, def int) int {
	switch {
	case n <= 0:
		return def
	case n > MaxLimit:
		return MaxLimit
	}

	return n
}
