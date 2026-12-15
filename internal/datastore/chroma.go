package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterVector(VectorType{Type: "chroma", DefaultPort: 8000, Check: checkSSL, Open: openChroma})
}

// Chroma 1.x (and Chroma Cloud) is reached over its API v2. The database
// field is "tenant/database", or a database of the default tenant; empty is
// default_tenant/default_database. A password alone is a token, sent as
// x-chroma-token as Chroma Cloud expects; with a username the account signs
// in with basic authentication.
//
// A record is a point: its metadata the payload, and its document, when it
// has one, the payload's "document". Filters are Chroma where clauses on the
// metadata, such as {"lang": "en"} or {"$and": [...]}. Scores are
// distances: smaller is nearer, and the threshold keeps those up to it.

type chroma struct {
	h    *httpStore
	base string
}

func openChroma(c *store.Connection, password string) (VectorStore, error) {
	base, client, err := endpoint(c, 8000)
	if err != nil {
		return nil, err
	}

	tenant, database := "default_tenant", "default_database"

	if db := strings.TrimSpace(c.Database); db != "" {
		if t, d, ok := strings.Cut(db, "/"); ok {
			tenant, database = t, d
		} else {
			database = db
		}
	}

	header := http.Header{}

	switch {
	case c.Username != "":
		header.Set("Authorization", basicAuth(c.Username, password))
	case password != "":
		header.Set("X-Chroma-Token", password)
	}

	return &chroma{
		h:    &httpStore{name: "chroma", base: base, client: client, header: header, userCreds: c.UserCredentials},
		base: "/api/v2/tenants/" + url.PathEscape(tenant) + "/databases/" + url.PathEscape(database),
	}, nil
}

func (c *chroma) do(ctx context.Context, method, path string, body, out any) error {
	status, data, err := c.h.sendJSON(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}

	if status >= 300 {
		var e struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}

		msg := http.StatusText(status)
		if decode(data, &e) == nil && (e.Message != "" || e.Error != "") {
			msg = strings.TrimSpace(e.Error + ": " + e.Message)
		}

		if status >= 500 {
			return c.h.connErr("%s", msg)
		}

		return refused("%s", msg)
	}

	if out == nil {
		return nil
	}

	if err := decode(data, out); err != nil {
		return c.h.connErr("the answer is not JSON; %w", err)
	}

	return nil
}

type chromaCollection struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Dimension     *int   `json:"dimension"`
	Configuration struct {
		HNSW *struct {
			Space string `json:"space"`
		} `json:"hnsw"`
		SPANN *struct {
			Space string `json:"space"`
		} `json:"spann"`
	} `json:"configuration_json"`
	Metadata map[string]any `json:"metadata"`
}

func (c *chroma) collection(ctx context.Context, name string) (*chromaCollection, error) {
	var col chromaCollection
	if err := c.do(ctx, http.MethodGet, "/collections/"+url.PathEscape(name), nil, &col); err != nil {
		return nil, err
	}

	return &col, nil
}

func (c *chroma) path(ctx context.Context, name, op string) (string, error) {
	col, err := c.collection(ctx, name)
	if err != nil {
		return "", err
	}

	return "/collections/" + url.PathEscape(col.ID) + "/" + op, nil
}

func (c *chroma) Collections(ctx context.Context) ([]Collection, error) {
	list := []Collection{}

	// Collections come a page at a time.
	for offset := 0; ; offset += 100 {
		var page []chromaCollection
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/collections?limit=100&offset=%d", offset), nil, &page); err != nil {
			return nil, err
		}

		for _, col := range page {
			list = append(list, Collection{Name: col.Name})
		}

		if len(page) < 100 || offset >= 10000 {
			break
		}
	}

	sortBy(list, func(c Collection) string { return c.Name })

	return list, nil
}

func (c *chroma) Collection(ctx context.Context, name string) (*Collection, error) {
	col, err := c.collection(ctx, name)
	if err != nil {
		return nil, err
	}

	space := ""

	switch {
	case col.Configuration.HNSW != nil:
		space = col.Configuration.HNSW.Space
	case col.Configuration.SPANN != nil:
		space = col.Configuration.SPANN.Space
	default:
		space, _ = col.Metadata["hnsw:space"].(string)
	}

	size := 0
	if col.Dimension != nil {
		size = *col.Dimension
	}

	out := &Collection{Name: name, Vectors: []VectorParams{{Size: size, Distance: space}}, Payload: []PayloadField{}}

	var n int64
	if c.do(ctx, http.MethodGet, "/collections/"+url.PathEscape(col.ID)+"/count", nil, &n) == nil {
		out.Points = &n
	}

	return out, nil
}

type chromaRecords struct {
	IDs        []string         `json:"ids"`
	Embeddings [][]float64      `json:"embeddings"`
	Metadatas  []map[string]any `json:"metadatas"`
	Documents  []*string        `json:"documents"`
}

func (r *chromaRecords) point(i int, withVectors bool) Point {
	p := Point{ID: r.IDs[i], Payload: map[string]any{}}

	if i < len(r.Metadatas) {
		for k, v := range r.Metadatas[i] {
			p.Payload[k] = v
		}
	}

	if i < len(r.Documents) && r.Documents[i] != nil {
		p.Payload["document"] = *r.Documents[i]
	}

	if withVectors && i < len(r.Embeddings) {
		p.Vector = r.Embeddings[i]
	}

	return p
}

func include(withVectors bool, more ...string) []string {
	list := append([]string{"metadatas", "documents"}, more...)
	if withVectors {
		list = append(list, "embeddings")
	}

	return list
}

func (c *chroma) Scroll(ctx context.Context, collection string, req ScrollRequest) (*ScrollResult, error) {
	where, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	path, err := c.path(ctx, collection, "get")
	if err != nil {
		return nil, err
	}

	offset := 0
	if req.Offset != nil {
		if offset, err = intOffset(req.Offset); err != nil {
			return nil, err
		}
	}

	body := map[string]any{"limit": req.Limit, "offset": offset, "include": include(req.WithVectors)}
	if where != nil {
		body["where"] = where
	}

	var r chromaRecords
	if err := c.do(ctx, http.MethodPost, path, body, &r); err != nil {
		return nil, err
	}

	res := &ScrollResult{Points: make([]Point, len(r.IDs))}
	for i := range r.IDs {
		res.Points[i] = r.point(i, req.WithVectors)
	}

	if len(r.IDs) == req.Limit {
		res.Next = offset + req.Limit
	}

	return res, nil
}

func (c *chroma) Search(ctx context.Context, collection string, req SearchRequest) ([]Point, error) {
	where, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	col, err := c.collection(ctx, collection)
	if err != nil {
		return nil, err
	}

	base := "/collections/" + url.PathEscape(col.ID)
	query := req.Vector

	// By id: the record's own embedding is the query.
	if req.ID != nil {
		var r chromaRecords
		if err := c.do(ctx, http.MethodPost, base+"/get", map[string]any{"ids": []string{fmt.Sprint(req.ID)}, "include": []string{"embeddings"}}, &r); err != nil {
			return nil, err
		}

		if len(r.Embeddings) == 0 {
			return nil, refused("no record with id %v", req.ID)
		}

		query = r.Embeddings[0]
	}

	if col.Dimension != nil && len(query) != *col.Dimension {
		return nil, refused("the vector has %d numbers; the collection holds %d", len(query), *col.Dimension)
	}

	body := map[string]any{"query_embeddings": [][]float64{query}, "n_results": req.Limit, "include": include(req.WithVectors, "distances")}
	if where != nil {
		body["where"] = where
	}

	var out struct {
		IDs        [][]string         `json:"ids"`
		Distances  [][]*float64       `json:"distances"`
		Embeddings [][][]float64      `json:"embeddings"`
		Metadatas  [][]map[string]any `json:"metadatas"`
		Documents  [][]*string        `json:"documents"`
	}

	if err := c.do(ctx, http.MethodPost, base+"/query", body, &out); err != nil {
		return nil, err
	}

	points := []Point{}
	if len(out.IDs) == 0 {
		return points, nil
	}

	r := chromaRecords{IDs: out.IDs[0]}
	if len(out.Metadatas) > 0 {
		r.Metadatas = out.Metadatas[0]
	}

	if len(out.Documents) > 0 {
		r.Documents = out.Documents[0]
	}

	if len(out.Embeddings) > 0 {
		r.Embeddings = out.Embeddings[0]
	}

	for i := range r.IDs {
		p := r.point(i, req.WithVectors)

		if len(out.Distances) > 0 && i < len(out.Distances[0]) {
			p.Score = out.Distances[0][i]
		}

		if req.ScoreThreshold != nil && p.Score != nil && *p.Score > *req.ScoreThreshold {
			continue
		}

		points = append(points, p)
	}

	return points, nil
}

func (c *chroma) Count(ctx context.Context, collection string, filter json.RawMessage) (int64, error) {
	where, err := objectFilter(filter)
	if err != nil {
		return 0, err
	}

	col, err := c.collection(ctx, collection)
	if err != nil {
		return 0, err
	}

	base := "/collections/" + url.PathEscape(col.ID)

	if where == nil {
		var n int64
		err := c.do(ctx, http.MethodGet, base+"/count", nil, &n)

		return n, err
	}

	// Count takes no filter: the matching ids are read instead.
	var r chromaRecords
	if err := c.do(ctx, http.MethodPost, base+"/get", map[string]any{"where": where, "include": []string{}}, &r); err != nil {
		return 0, err
	}

	return int64(len(r.IDs)), nil
}

func (c *chroma) Upsert(ctx context.Context, collection string, points []Point) error {
	path, err := c.path(ctx, collection, "upsert")
	if err != nil {
		return err
	}

	ids := make([]string, len(points))
	embeddings := make([]any, len(points))
	metadatas := make([]map[string]any, len(points))
	documents := make([]*string, len(points))
	hasDocs := false

	for i, p := range points {
		ids[i], embeddings[i] = fmt.Sprint(p.ID), p.Vector

		meta := map[string]any{}

		for k, v := range p.Payload {
			if s, ok := v.(string); ok && k == "document" {
				documents[i], hasDocs = &s, true

				continue
			}

			meta[k] = v
		}

		if len(meta) > 0 {
			metadatas[i] = meta
		}
	}

	body := map[string]any{"ids": ids, "embeddings": embeddings, "metadatas": metadatas}
	if hasDocs {
		body["documents"] = documents
	}

	return c.do(ctx, http.MethodPost, path, body, nil)
}

func (c *chroma) Delete(ctx context.Context, collection string, ids []any, filter json.RawMessage) error {
	path, err := c.path(ctx, collection, "delete")
	if err != nil {
		return err
	}

	body := map[string]any{}

	if len(ids) > 0 {
		list := make([]string, len(ids))
		for i, id := range ids {
			list[i] = fmt.Sprint(id)
		}

		body["ids"] = list
	} else {
		where, err := objectFilter(filter)
		if err != nil {
			return err
		}

		body["where"] = where
	}

	return c.do(ctx, http.MethodPost, path, body, nil)
}
