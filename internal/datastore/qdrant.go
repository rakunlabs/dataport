package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterVector(VectorType{Type: "qdrant", DefaultPort: 6333, Check: checkSSL, Open: openQdrant})
}

// Qdrant is reached over its REST API. The password is the API key; there
// is no username.

type qdrant struct{ h *httpStore }

func openQdrant(c *store.Connection, password string) (VectorStore, error) {
	base, client, err := endpoint(c, 6333)
	if err != nil {
		return nil, err
	}

	header := http.Header{}
	if password != "" {
		header.Set("Api-Key", password)
	}

	return &qdrant{h: &httpStore{name: "qdrant", base: base, client: client, header: header, userCreds: c.UserCredentials}}, nil
}

func (q *qdrant) do(ctx context.Context, method, path string, body, out any) error {
	status, data, err := q.h.sendJSON(ctx, method, path, body)
	if err != nil {
		return err
	}

	var env struct {
		Result json.RawMessage `json:"result"`
		Status json.RawMessage `json:"status"`
	}

	decodeErr := decode(data, &env)

	switch {
	case status == http.StatusNotFound && decodeErr != nil:
		return errNotFound
	case status >= 300:
		msg := statusError(env.Status)
		if msg == "" {
			msg = http.StatusText(status)
		}

		if status >= 500 {
			return q.h.connErr("%s", msg)
		}

		return refused("%s", msg)
	case decodeErr != nil:
		return q.h.connErr("the answer is not JSON; %w", decodeErr)
	}

	if out == nil {
		return nil
	}

	return decode(env.Result, out)
}

func statusError(raw json.RawMessage) string {
	var s struct {
		Error string `json:"error"`
	}

	if json.Unmarshal(raw, &s) == nil {
		return s.Error
	}

	return ""
}

func collectionPath(name string) string {
	return "/collections/" + url.PathEscape(name)
}

func (q *qdrant) Collections(ctx context.Context) ([]Collection, error) {
	var out struct {
		Collections []Collection `json:"collections"`
	}

	if err := q.do(ctx, http.MethodGet, "/collections", nil, &out); err != nil {
		return nil, err
	}

	if out.Collections == nil {
		out.Collections = []Collection{}
	}

	return out.Collections, nil
}

func (q *qdrant) Collection(ctx context.Context, name string) (*Collection, error) {
	var info struct {
		Status      string `json:"status"`
		PointsCount *int64 `json:"points_count"`
		Config      struct {
			Params struct {
				Vectors       json.RawMessage            `json:"vectors"`
				SparseVectors map[string]json.RawMessage `json:"sparse_vectors"`
			} `json:"params"`
		} `json:"config"`
		PayloadSchema map[string]struct {
			DataType string `json:"data_type"`
		} `json:"payload_schema"`
	}

	if err := q.do(ctx, http.MethodGet, collectionPath(name), nil, &info); err != nil {
		return nil, err
	}

	c := &Collection{Name: name, Status: info.Status, Points: info.PointsCount, Vectors: vectorParams(info.Config.Params.Vectors), Payload: []PayloadField{}}

	for n := range info.Config.Params.SparseVectors {
		c.Vectors = append(c.Vectors, VectorParams{Name: n, Sparse: true})
	}

	for n, f := range info.PayloadSchema {
		c.Payload = append(c.Payload, PayloadField{Name: n, Type: f.DataType})
	}

	sortBy(c.Vectors, func(v VectorParams) string { return v.Name })
	sortBy(c.Payload, func(f PayloadField) string { return f.Name })

	return c, nil
}

// vectorParams reads a collection's vectors: one unnamed {size, distance}
// or a map of them by name.
func vectorParams(raw json.RawMessage) []VectorParams {
	type params struct {
		Size     json.Number `json:"size"`
		Distance string      `json:"distance"`
	}

	var one params
	if json.Unmarshal(raw, &one) == nil && one.Size != "" {
		n, _ := one.Size.Int64()

		return []VectorParams{{Size: int(n), Distance: one.Distance}}
	}

	var named map[string]params
	if json.Unmarshal(raw, &named) != nil {
		return []VectorParams{}
	}

	list := make([]VectorParams, 0, len(named))
	for name, p := range named {
		n, _ := p.Size.Int64()
		list = append(list, VectorParams{Name: name, Size: int(n), Distance: p.Distance})
	}

	return list
}

func (q *qdrant) Scroll(ctx context.Context, collection string, req ScrollRequest) (*ScrollResult, error) {
	body := map[string]any{"limit": req.Limit, "with_payload": true, "with_vector": req.WithVectors}
	f, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	if f != nil {
		body["filter"] = f
	}

	if req.Offset != nil {
		body["offset"] = req.Offset
	}

	var out struct {
		Points []Point `json:"points"`
		Next   any     `json:"next_page_offset"`
	}

	if err := q.do(ctx, http.MethodPost, collectionPath(collection)+"/points/scroll", body, &out); err != nil {
		return nil, err
	}

	if out.Points == nil {
		out.Points = []Point{}
	}

	return &ScrollResult{Points: out.Points, Next: out.Next}, nil
}

// Search uses the query API (Qdrant 1.10 and later), and search or
// recommend on older servers.
func (q *qdrant) Search(ctx context.Context, collection string, req SearchRequest) ([]Point, error) {
	body := map[string]any{"limit": req.Limit, "with_payload": true, "with_vector": req.WithVectors}
	f, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	if f != nil {
		body["filter"] = f
	}

	if req.ScoreThreshold != nil {
		body["score_threshold"] = *req.ScoreThreshold
	}

	query := map[string]any{}
	maps.Copy(query, body)

	if req.Using != "" {
		query["using"] = req.Using
	}

	if req.ID != nil {
		query["query"] = req.ID
	} else {
		query["query"] = req.Vector
	}

	var out struct {
		Points []Point `json:"points"`
	}

	err = q.do(ctx, http.MethodPost, collectionPath(collection)+"/points/query", query, &out)
	if !errors.Is(err, errNotFound) {
		if err != nil {
			return nil, err
		}

		if out.Points == nil {
			out.Points = []Point{}
		}

		return out.Points, nil
	}

	path := "/points/search"

	if req.ID != nil {
		path = "/points/recommend"
		body["positive"] = []any{req.ID}

		if req.Using != "" {
			body["using"] = req.Using
		}
	} else if req.Using != "" {
		body["vector"] = map[string]any{"name": req.Using, "vector": req.Vector}
	} else {
		body["vector"] = req.Vector
	}

	var points []Point
	if err := q.do(ctx, http.MethodPost, collectionPath(collection)+path, body, &points); err != nil {
		return nil, err
	}

	if points == nil {
		points = []Point{}
	}

	return points, nil
}

func (q *qdrant) Count(ctx context.Context, collection string, filter json.RawMessage) (int64, error) {
	body := map[string]any{"exact": true}
	f, err := objectFilter(filter)
	if err != nil {
		return 0, err
	}

	if f != nil {
		body["filter"] = f
	}

	var out struct {
		Count int64 `json:"count"`
	}

	err = q.do(ctx, http.MethodPost, collectionPath(collection)+"/points/count", body, &out)

	return out.Count, err
}

func (q *qdrant) Upsert(ctx context.Context, collection string, points []Point) error {
	list := make([]map[string]any, len(points))
	for i, p := range points {
		m := map[string]any{"id": p.ID, "vector": p.Vector}
		if p.Payload != nil {
			m["payload"] = p.Payload
		}

		list[i] = m
	}

	return q.do(ctx, http.MethodPut, collectionPath(collection)+"/points?wait=true", map[string]any{"points": list}, nil)
}

func (q *qdrant) Delete(ctx context.Context, collection string, ids []any, filter json.RawMessage) error {
	body := map[string]any{}
	if len(ids) > 0 {
		body["points"] = ids
	} else {
		f, err := objectFilter(filter)
		if err != nil {
			return err
		}

		body["filter"] = f
	}

	return q.do(ctx, http.MethodPost, collectionPath(collection)+"/points/delete?wait=true", body, nil)
}
