package datastore

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	for _, t := range []string{"elasticsearch", "opensearch"} {
		RegisterVector(VectorType{
			Type: t, DefaultPort: 9200, Check: checkSSL,
			Open: func(c *store.Connection, password string) (VectorStore, error) {
				return openSearch(c, password, t == "opensearch")
			},
		})
	}
}

// Elasticsearch and OpenSearch keep vectors in index fields: dense_vector
// in Elasticsearch 8, knn_vector in OpenSearch. An index is a collection,
// a document a point: _id its id, the vector fields its vector and the rest
// of _source its payload. Filters are query DSL objects, such as
// {"term": {"lang": "en"}}.
//
// With a username the account signs in with basic authentication; a
// password alone is an API key (the encoded form Elasticsearch shows).

type search struct {
	h          *httpStore
	openSearch bool
}

func openSearch(c *store.Connection, password string, os bool) (VectorStore, error) {
	base, client, err := endpoint(c, 9200)
	if err != nil {
		return nil, err
	}

	name := "elasticsearch"
	if os {
		name = "opensearch"
	}

	header := http.Header{}

	switch {
	case c.Username != "":
		header.Set("Authorization", basicAuth(c.Username, password))
	case password != "":
		header.Set("Authorization", "ApiKey "+password)
	}

	return &search{h: &httpStore{name: name, base: base, client: client, header: header, userCreds: c.UserCredentials}, openSearch: os}, nil
}

func (s *search) check(status int, data []byte, out any) error {
	if status >= 300 {
		var e struct {
			Error json.RawMessage `json:"error"`
		}

		msg := http.StatusText(status)

		if decode(data, &e) == nil && len(e.Error) > 0 {
			var detail struct {
				Type   string `json:"type"`
				Reason string `json:"reason"`
			}

			if json.Unmarshal(e.Error, &detail) == nil && detail.Reason != "" {
				msg = detail.Type + ": " + detail.Reason
			} else if json.Unmarshal(e.Error, &msg) != nil {
				msg = string(e.Error)
			}
		}

		if status >= 500 {
			return s.h.connErr("%s", msg)
		}

		return refused("%s", msg)
	}

	if out == nil {
		return nil
	}

	if err := decode(data, out); err != nil {
		return s.h.connErr("the answer is not JSON; %w", err)
	}

	return nil
}

func (s *search) do(ctx context.Context, method, path string, body, out any) error {
	status, data, err := s.h.sendJSON(ctx, method, path, body)
	if err != nil {
		return err
	}

	return s.check(status, data, out)
}

func indexPath(name string) string { return "/" + url.PathEscape(name) }

func (s *search) Collections(ctx context.Context) ([]Collection, error) {
	var rows []struct {
		Index string `json:"index"`
	}

	if err := s.do(ctx, http.MethodGet, "/_cat/indices?format=json&h=index&expand_wildcards=open", nil, &rows); err != nil {
		return nil, err
	}

	list := []Collection{}

	for _, r := range rows {
		// Hidden and system indices start with a dot.
		if !strings.HasPrefix(r.Index, ".") {
			list = append(list, Collection{Name: r.Index})
		}
	}

	sortBy(list, func(c Collection) string { return c.Name })

	return list, nil
}

// searchMapping is what the client needs of an index.
type searchMapping struct {
	vectors []VectorParams
	fields  []PayloadField
}

func (m *searchMapping) vectorNames() []string {
	names := make([]string, len(m.vectors))
	for i, v := range m.vectors {
		names[i] = v.Name
	}

	return names
}

func (m *searchMapping) isVector(name string) bool {
	for _, v := range m.vectors {
		if v.Name == name {
			return true
		}
	}

	return false
}

type mappingProp struct {
	Type       string                  `json:"type"`
	Dims       json.Number             `json:"dims"`
	Dimension  json.Number             `json:"dimension"`
	Similarity string                  `json:"similarity"`
	SpaceType  string                  `json:"space_type"`
	Method     *struct{ Space string } `json:"method"`
	Properties map[string]mappingProp  `json:"properties"`
}

func (s *search) mapping(ctx context.Context, index string) (*searchMapping, error) {
	var out map[string]struct {
		Mappings struct {
			Properties map[string]mappingProp `json:"properties"`
		} `json:"mappings"`
	}

	if err := s.do(ctx, http.MethodGet, indexPath(index)+"/_mapping", nil, &out); err != nil {
		return nil, err
	}

	m := &searchMapping{}

	var walk func(prefix string, props map[string]mappingProp)

	walk = func(prefix string, props map[string]mappingProp) {
		for name, p := range props {
			full := prefix + name

			switch p.Type {
			case "dense_vector", "knn_vector":
				size := p.Dims
				if size == "" {
					size = p.Dimension
				}

				n, _ := size.Int64()

				dist := p.Similarity
				if dist == "" {
					dist = p.SpaceType
				}

				if dist == "" && p.Method != nil {
					dist = p.Method.Space
				}

				m.vectors = append(m.vectors, VectorParams{Name: full, Size: int(n), Distance: dist})
			case "", "object", "nested":
				walk(full+".", p.Properties)
			default:
				m.fields = append(m.fields, PayloadField{Name: full, Type: p.Type})
			}
		}
	}

	// An alias maps to its indices; their mappings are read together.
	for _, ix := range out {
		walk("", ix.Mappings.Properties)
	}

	sortBy(m.vectors, func(v VectorParams) string { return v.Name })
	sortBy(m.fields, func(f PayloadField) string { return f.Name })

	return m, nil
}

func (s *search) Collection(ctx context.Context, name string) (*Collection, error) {
	m, err := s.mapping(ctx, name)
	if err != nil {
		return nil, err
	}

	c := &Collection{Name: name, Vectors: m.vectors, Payload: m.fields}
	if c.Vectors == nil {
		c.Vectors = []VectorParams{}
	}

	if c.Payload == nil {
		c.Payload = []PayloadField{}
	}

	var rows []struct {
		Health string      `json:"health"`
		Count  json.Number `json:"docs.count"`
	}

	if s.do(ctx, http.MethodGet, "/_cat/indices"+indexPath(name)+"?format=json&h=health,docs.count", nil, &rows) == nil && len(rows) == 1 {
		c.Status = rows[0].Health
		if n, err := rows[0].Count.Int64(); err == nil {
			c.Points = &n
		}
	}

	return c, nil
}

// hit is one document of a search answer.
type hit struct {
	ID     string         `json:"_id"`
	Score  *float64       `json:"_score"`
	Source map[string]any `json:"_source"`
}

func (m *searchMapping) point(h hit, withVectors bool) Point {
	p := Point{ID: h.ID, Score: h.Score, Payload: map[string]any{}}
	vectors := map[string]any{}

	for k, v := range h.Source {
		if m.isVector(k) {
			vectors[k] = v
		} else {
			p.Payload[k] = v
		}
	}

	if withVectors && len(vectors) > 0 {
		if len(m.vectors) == 1 {
			p.Vector = vectors[m.vectors[0].Name]
		} else {
			p.Vector = vectors
		}
	}

	return p
}

func (m *searchMapping) source(withVectors bool) any {
	if withVectors || len(m.vectors) == 0 {
		return true
	}

	return map[string]any{"excludes": m.vectorNames()}
}

func (s *search) hits(ctx context.Context, index string, body map[string]any, m *searchMapping, withVectors bool) ([]Point, error) {
	var out struct {
		Hits struct {
			Hits []hit `json:"hits"`
		} `json:"hits"`
	}

	if err := s.do(ctx, http.MethodPost, indexPath(index)+"/_search", body, &out); err != nil {
		return nil, err
	}

	points := make([]Point, len(out.Hits.Hits))
	for i, h := range out.Hits.Hits {
		points[i] = m.point(h, withVectors)
	}

	return points, nil
}

// maxResultWindow is the default limit on from + size of a search.
const maxResultWindow = 10000

func (s *search) Scroll(ctx context.Context, index string, req ScrollRequest) (*ScrollResult, error) {
	filter, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	m, err := s.mapping(ctx, index)
	if err != nil {
		return nil, err
	}

	from := 0
	if req.Offset != nil {
		if from, err = intOffset(req.Offset); err != nil {
			return nil, err
		}
	}

	size := min(req.Limit, maxResultWindow-from)
	if size <= 0 {
		return nil, refused("searches page through at most %d documents; narrow the filter", maxResultWindow)
	}

	body := map[string]any{"from": from, "size": size, "_source": m.source(req.WithVectors), "track_total_hits": false, "sort": []string{"_doc"}}
	if filter != nil {
		body["query"] = filter
	}

	points, err := s.hits(ctx, index, body, m, req.WithVectors)
	if err != nil {
		return nil, err
	}

	// A plain listing has no score.
	for i := range points {
		points[i].Score = nil
	}

	res := &ScrollResult{Points: points}
	if len(points) == size && from+size < maxResultWindow {
		res.Next = from + size
	}

	return res, nil
}

func (m *searchMapping) vectorField(using string) (string, error) {
	if using != "" {
		if !m.isVector(using) {
			return "", refused("the index has no vector field %q", using)
		}

		return using, nil
	}

	if len(m.vectors) != 1 {
		return "", refused("the index has %d vector fields; choose one", len(m.vectors))
	}

	return m.vectors[0].Name, nil
}

func (s *search) Search(ctx context.Context, index string, req SearchRequest) ([]Point, error) {
	filter, err := objectFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	m, err := s.mapping(ctx, index)
	if err != nil {
		return nil, err
	}

	field, err := m.vectorField(req.Using)
	if err != nil {
		return nil, err
	}

	var query any = req.Vector

	// By id: the document's own vector is the query.
	if req.ID != nil {
		var doc struct {
			Found  bool           `json:"found"`
			Source map[string]any `json:"_source"`
		}

		err := s.do(ctx, http.MethodGet, indexPath(index)+"/_doc/"+url.PathEscape(fmt.Sprint(req.ID))+"?_source_includes="+url.QueryEscape(field), nil, &doc)
		if err != nil || !doc.Found || doc.Source[field] == nil {
			return nil, refused("no document with id %v and a %s vector", req.ID, field)
		}

		query = doc.Source[field]
	}

	body := map[string]any{"size": req.Limit, "_source": m.source(req.WithVectors)}

	if req.ScoreThreshold != nil {
		body["min_score"] = *req.ScoreThreshold
	}

	if s.openSearch {
		knn := map[string]any{"vector": query, "k": req.Limit}
		if filter != nil {
			knn["filter"] = filter
		}

		body["query"] = map[string]any{"knn": map[string]any{field: knn}}
	} else {
		knn := map[string]any{"field": field, "query_vector": query, "k": req.Limit, "num_candidates": min(max(req.Limit*10, 100), maxResultWindow)}
		if filter != nil {
			knn["filter"] = filter
		}

		body["knn"] = knn
	}

	return s.hits(ctx, index, body, m, req.WithVectors)
}

func (s *search) Count(ctx context.Context, index string, filter json.RawMessage) (int64, error) {
	f, err := objectFilter(filter)
	if err != nil {
		return 0, err
	}

	var body any
	if f != nil {
		body = map[string]any{"query": f}
	}

	var out struct {
		Count int64 `json:"count"`
	}

	err = s.do(ctx, http.MethodPost, indexPath(index)+"/_count", body, &out)

	return out.Count, err
}

// bulk sends actions to the bulk API and reports the first that failed.
func (s *search) bulk(ctx context.Context, lines []any) error {
	var b bytes.Buffer

	enc := json.NewEncoder(&b)
	for _, l := range lines {
		if err := enc.Encode(l); err != nil {
			return err
		}
	}

	status, data, err := s.h.send(ctx, http.MethodPost, "/_bulk?refresh=wait_for", "application/x-ndjson", b.Bytes())
	if err != nil {
		return err
	}

	var out struct {
		Errors bool `json:"errors"`
		Items  []map[string]struct {
			Error any `json:"error"`
		} `json:"items"`
	}

	if err := s.check(status, data, &out); err != nil {
		return err
	}

	if !out.Errors {
		return nil
	}

	for i, item := range out.Items {
		for _, r := range item {
			if r.Error != nil {
				msg, _ := json.Marshal(r.Error)

				return refused("document %d: %s", i+1, msg)
			}
		}
	}

	return refused("some documents failed")
}

func (s *search) Upsert(ctx context.Context, index string, points []Point) error {
	m, err := s.mapping(ctx, index)
	if err != nil {
		return err
	}

	lines := make([]any, 0, 2*len(points))

	for i, p := range points {
		doc := map[string]any{}
		maps.Copy(doc, p.Payload)

		switch v := p.Vector.(type) {
		case map[string]any:
			maps.Copy(doc, v)
		default:
			field, err := m.vectorField("")
			if err != nil {
				return fmt.Errorf("point %d: give the vectors by field name; %w", i+1, err)
			}

			doc[field] = v
		}

		lines = append(lines, map[string]any{"index": map[string]any{"_index": index, "_id": fmt.Sprint(p.ID)}}, doc)
	}

	return s.bulk(ctx, lines)
}

func (s *search) Delete(ctx context.Context, index string, ids []any, filter json.RawMessage) error {
	if len(ids) > 0 {
		lines := make([]any, len(ids))
		for i, id := range ids {
			lines[i] = map[string]any{"delete": map[string]any{"_index": index, "_id": fmt.Sprint(id)}}
		}

		return s.bulk(ctx, lines)
	}

	f, err := objectFilter(filter)
	if err != nil {
		return err
	}

	return s.do(ctx, http.MethodPost, indexPath(index)+"/_delete_by_query?refresh=true", map[string]any{"query": f}, nil)
}
