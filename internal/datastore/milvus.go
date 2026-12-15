package datastore

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func init() {
	RegisterVector(VectorType{Type: "milvus", DefaultPort: 19530, Check: checkSSL, Open: openMilvus})
}

// Milvus (and Zilliz Cloud) is reached over its RESTful API v2, which
// Milvus 2.4 and later serve on the gRPC port. The database field names the
// Milvus database, empty for "default". The account is username:password,
// or an API key in the password field alone. Filters are boolean
// expressions in a JSON string, such as "lang == \"en\" and year > 2020".
//
// A Milvus entity is a row of fields: the primary key is the point's id,
// the vector fields its vector and the rest, dynamic fields included, its
// payload.

type milvus struct {
	h  *httpStore
	db string
}

func openMilvus(c *store.Connection, password string) (VectorStore, error) {
	base, client, err := endpoint(c, 19530)
	if err != nil {
		return nil, err
	}

	header := http.Header{}

	token := password
	if c.Username != "" {
		token = c.Username + ":" + password
	}

	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}

	return &milvus{h: &httpStore{name: "milvus", base: base, client: client, header: header, userCreds: c.UserCredentials}, db: c.Database}, nil
}

// Milvus answers 200 with a code: 0 is success, 1800 and 80001-80002 a
// refused account.
func (m *milvus) do(ctx context.Context, path string, body map[string]any, out any) error {
	if m.db != "" {
		body["dbName"] = m.db
	}

	status, data, err := m.h.sendJSON(ctx, http.MethodPost, "/v2/vectordb"+path, body)
	if err != nil {
		return err
	}

	var env struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}

	if err := decode(data, &env); err != nil {
		if status == http.StatusNotFound {
			return m.h.connErr("no RESTful API v2 here; it needs Milvus 2.4 or later")
		}

		return m.h.connErr("the answer is not JSON (%d)", status)
	}

	switch {
	case env.Code == 1800 || env.Code == 80001 || env.Code == 80002:
		return &engine.ConnError{Err: fmt.Errorf("milvus refused the account or key; %s", env.Message), Auth: true, UserCredentials: m.h.userCreds}
	case env.Code != 0 && env.Code != 200:
		return refused("%s", env.Message)
	}

	if out == nil || len(env.Data) == 0 {
		return nil
	}

	return decode(env.Data, out)
}

// milvusSchema is what the client needs of a collection.
type milvusSchema struct {
	pk      string
	pkText  bool
	vectors []VectorParams
	// metric of each vector field, from its index.
	metric map[string]string
	load   string
}

func (s *milvusSchema) isVector(name string) bool {
	for _, v := range s.vectors {
		if v.Name == name {
			return true
		}
	}

	return false
}

func (m *milvus) schema(ctx context.Context, collection string) (*milvusSchema, error) {
	var d struct {
		Fields []struct {
			Name       string `json:"name"`
			Type       string `json:"type"`
			PrimaryKey bool   `json:"primaryKey"`
			Params     []struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			} `json:"params"`
		} `json:"fields"`
		Indexes []struct {
			FieldName  string `json:"fieldName"`
			MetricType string `json:"metricType"`
		} `json:"indexes"`
		Load string `json:"load"`
	}

	if err := m.do(ctx, "/collections/describe", map[string]any{"collectionName": collection}, &d); err != nil {
		return nil, err
	}

	s := &milvusSchema{metric: map[string]string{}, load: d.Load}

	for _, ix := range d.Indexes {
		s.metric[ix.FieldName] = ix.MetricType
	}

	for _, f := range d.Fields {
		if f.PrimaryKey {
			s.pk, s.pkText = f.Name, f.Type == "VarChar"
		}

		if !strings.HasSuffix(f.Type, "Vector") {
			continue
		}

		v := VectorParams{Name: f.Name, Distance: s.metric[f.Name], Sparse: f.Type == "SparseFloatVector"}

		for _, p := range f.Params {
			if p.Key == "dim" {
				v.Size, _ = strconv.Atoi(p.Value)
			}
		}

		s.vectors = append(s.vectors, v)
	}

	return s, nil
}

func (m *milvus) Collections(ctx context.Context) ([]Collection, error) {
	var names []string
	if err := m.do(ctx, "/collections/list", map[string]any{}, &names); err != nil {
		return nil, err
	}

	list := make([]Collection, len(names))
	for i, n := range names {
		list[i] = Collection{Name: n}
	}

	sortBy(list, func(c Collection) string { return c.Name })

	return list, nil
}

func (m *milvus) Collection(ctx context.Context, name string) (*Collection, error) {
	s, err := m.schema(ctx, name)
	if err != nil {
		return nil, err
	}

	c := &Collection{Name: name, Status: strings.TrimPrefix(s.load, "LoadState"), Vectors: s.vectors, Payload: []PayloadField{}}

	var stats struct {
		RowCount json.Number `json:"rowCount"`
	}

	if m.do(ctx, "/collections/get_stats", map[string]any{"collectionName": name}, &stats) == nil {
		if n, err := stats.RowCount.Int64(); err == nil {
			c.Points = &n
		}
	}

	return c, nil
}

// point turns an entity into a point.
func (s *milvusSchema) point(row map[string]any, withVectors bool) Point {
	p := Point{ID: row[s.pk], Payload: map[string]any{}}
	vectors := map[string]any{}

	for k, v := range row {
		switch {
		case k == s.pk:
		case k == "distance":
			if n, ok := v.(json.Number); ok {
				if f, err := n.Float64(); err == nil {
					p.Score = &f
				}
			}
		case s.isVector(k):
			vectors[k] = v
		default:
			p.Payload[k] = v
		}
	}

	if withVectors && len(vectors) > 0 {
		if len(s.vectors) == 1 {
			p.Vector = vectors[s.vectors[0].Name]
		} else {
			p.Vector = vectors
		}
	}

	return p
}

// allFields asks for every field, dynamic ones included; vectors not asked
// for are dropped from the points.
var allFields = []string{"*"}

// maxWindow is Milvus's limit on offset + limit of a query.
const maxWindow = 16384

func (m *milvus) Scroll(ctx context.Context, collection string, req ScrollRequest) (*ScrollResult, error) {
	filter, err := stringFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	s, err := m.schema(ctx, collection)
	if err != nil {
		return nil, err
	}

	offset := 0
	if req.Offset != nil {
		if offset, err = intOffset(req.Offset); err != nil {
			return nil, err
		}
	}

	limit := min(req.Limit, maxWindow-offset)
	if limit <= 0 {
		return nil, refused("Milvus pages through at most %d points; narrow the filter", maxWindow)
	}

	var rows []map[string]any
	if err := m.do(ctx, "/entities/query", map[string]any{
		"collectionName": collection, "filter": filter, "limit": limit, "offset": offset, "outputFields": allFields,
	}, &rows); err != nil {
		return nil, err
	}

	res := &ScrollResult{Points: make([]Point, len(rows))}
	for i, r := range rows {
		res.Points[i] = s.point(r, req.WithVectors)
	}

	if len(rows) == limit && offset+limit < maxWindow {
		res.Next = offset + limit
	}

	return res, nil
}

func intOffset(v any) (int, error) {
	switch x := v.(type) {
	case float64:
		return int(x), nil
	case json.Number:
		n, err := x.Int64()

		return int(n), err
	case int:
		return x, nil
	case string:
		return strconv.Atoi(x)
	}

	return 0, fmt.Errorf("%w: the offset is the next of the previous page", ErrBadRequest)
}

// vectorField is the dense vector a search uses: the one named, or the
// collection's only one.
func (s *milvusSchema) vectorField(using string) (string, error) {
	if using != "" {
		if !s.isVector(using) {
			return "", refused("the collection has no vector field %q", using)
		}

		return using, nil
	}

	var dense []string

	for _, v := range s.vectors {
		if !v.Sparse {
			dense = append(dense, v.Name)
		}
	}

	if len(dense) != 1 {
		return "", refused("the collection has %d vector fields; choose one", len(dense))
	}

	return dense[0], nil
}

func (m *milvus) Search(ctx context.Context, collection string, req SearchRequest) ([]Point, error) {
	filter, err := stringFilter(req.Filter)
	if err != nil {
		return nil, err
	}

	s, err := m.schema(ctx, collection)
	if err != nil {
		return nil, err
	}

	field, err := s.vectorField(req.Using)
	if err != nil {
		return nil, err
	}

	var query any = req.Vector

	// By id: the point's own vector is the query.
	if req.ID != nil {
		var rows []map[string]any
		if err := m.do(ctx, "/entities/get", map[string]any{"collectionName": collection, "id": []any{req.ID}, "outputFields": []string{field}}, &rows); err != nil {
			return nil, err
		}

		if len(rows) == 0 {
			return nil, refused("no point with id %v", req.ID)
		}

		query = rows[0][field]
	}

	body := map[string]any{
		"collectionName": collection, "data": []any{query}, "annsField": field, "limit": req.Limit,
		"filter": filter, "outputFields": allFields,
	}

	// A range search keeps the results past the threshold: above it for
	// similarities, below it for L2 distances.
	if req.ScoreThreshold != nil {
		body["searchParams"] = map[string]any{"params": map[string]any{"radius": *req.ScoreThreshold}}
	}

	var rows []map[string]any
	if err := m.do(ctx, "/entities/search", body, &rows); err != nil {
		return nil, err
	}

	points := make([]Point, len(rows))
	for i, r := range rows {
		points[i] = s.point(r, req.WithVectors)
	}

	return points, nil
}

func (m *milvus) Count(ctx context.Context, collection string, filter json.RawMessage) (int64, error) {
	f, err := stringFilter(filter)
	if err != nil {
		return 0, err
	}

	var rows []map[string]any
	if err := m.do(ctx, "/entities/query", map[string]any{"collectionName": collection, "filter": f, "outputFields": []string{"count(*)"}}, &rows); err != nil {
		return 0, err
	}

	if len(rows) == 0 {
		return 0, nil
	}

	n, _ := rows[0]["count(*)"].(json.Number)

	return n.Int64()
}

func (m *milvus) Upsert(ctx context.Context, collection string, points []Point) error {
	s, err := m.schema(ctx, collection)
	if err != nil {
		return err
	}

	rows := make([]map[string]any, len(points))

	for i, p := range points {
		row := map[string]any{}
		maps.Copy(row, p.Payload)

		row[s.pk] = p.ID

		switch v := p.Vector.(type) {
		case map[string]any:
			maps.Copy(row, v)
		default:
			field, err := s.vectorField("")
			if err != nil {
				return fmt.Errorf("point %d: give the vectors by field name; %w", i+1, err)
			}

			row[field] = v
		}

		rows[i] = row
	}

	return m.do(ctx, "/entities/upsert", map[string]any{"collectionName": collection, "data": rows}, nil)
}

func (m *milvus) Delete(ctx context.Context, collection string, ids []any, filter json.RawMessage) error {
	expr, err := stringFilter(filter)
	if err != nil {
		return err
	}

	if len(ids) > 0 {
		s, err := m.schema(ctx, collection)
		if err != nil {
			return err
		}

		list, err := json.Marshal(ids)
		if err != nil {
			return err
		}

		expr = s.pk + " in " + string(list)
	}

	if expr == "" {
		return fmt.Errorf("%w: give point ids or a filter", ErrBadRequest)
	}

	return m.do(ctx, "/entities/delete", map[string]any{"collectionName": collection, "filter": expr}, nil)
}
