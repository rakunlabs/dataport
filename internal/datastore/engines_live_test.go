package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"strconv"
	"testing"

	"github.com/rakunlabs/dataport/internal/store"
)

// liveConn reads host:port from env, or skips the test.
func liveConn(t *testing.T, env, dbType string) *store.Connection {
	t.Helper()

	addr := os.Getenv(env)
	if addr == "" {
		t.Skip(env + " is not set")
	}

	host, portText, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portText)

	return &store.Connection{DBType: dbType, Host: host, Port: port, Username: os.Getenv(env + "_USER"), Options: map[string]string{}}
}

// liveFlow runs the same calls on any vector store whose collection "live"
// holds three points: 1 and 2 with lang en near [1,0,0], 3 with lang tr.
func liveFlow(t *testing.T, v VectorStore, idOne any, enFilter, trFilter json.RawMessage) {
	t.Helper()

	ctx := context.Background()

	col, err := v.Collection(ctx, "live")
	if err != nil || len(col.Vectors) != 1 || col.Vectors[0].Size != 3 {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := v.Scroll(ctx, "live", ScrollRequest{Limit: 2})
	if err != nil || len(page.Points) != 2 || page.Next == nil {
		t.Fatalf("scroll: %+v %v", page, err)
	}

	next, err := v.Scroll(ctx, "live", ScrollRequest{Limit: 2, Offset: page.Next, WithVectors: true})
	if err != nil || len(next.Points) != 1 || next.Points[0].Vector == nil {
		t.Fatalf("second page: %+v %v", next, err)
	}

	if n, err := v.Count(ctx, "live", enFilter); err != nil || n != 2 {
		t.Fatalf("count: %d %v", n, err)
	}

	hits, err := v.Search(ctx, "live", SearchRequest{Vector: []float64{1, 0.05, 0}, Limit: 2})
	if err != nil || len(hits) != 2 || hits[0].Score == nil {
		t.Fatalf("search: %+v %v", hits, err)
	}

	hits, err = v.Search(ctx, "live", SearchRequest{ID: idOne, Limit: 3, Filter: trFilter})
	if err != nil || len(hits) != 1 || hits[0].Payload["lang"] != "tr" {
		t.Fatalf("search by id with filter: %+v %v", hits, err)
	}

	if _, err := v.Search(ctx, "live", SearchRequest{Vector: []float64{1, 0}, Limit: 2}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("wrong vector size: %v", err)
	}

	if err := v.Delete(ctx, "live", nil, trFilter); err != nil {
		t.Fatal(err)
	}

	if n, err := v.Count(ctx, "live", nil); err != nil || n != 2 {
		t.Fatalf("count after delete: %d %v", n, err)
	}

	if _, err := v.Collection(ctx, "nope"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("missing collection: %v", err)
	}
}

func TestMilvusLive(t *testing.T) {
	c := liveConn(t, "DATAPORT_TEST_MILVUS", "milvus")
	ctx := context.Background()

	v, err := OpenVector(c, os.Getenv("DATAPORT_TEST_MILVUS_KEY"))
	if err != nil {
		t.Fatal(err)
	}

	m := v.(*milvus)
	_ = m.do(ctx, "/collections/drop", map[string]any{"collectionName": "live"}, nil)

	if err := m.do(ctx, "/collections/create", map[string]any{
		"collectionName": "live", "dimension": 3, "metricType": "COSINE", "primaryFieldName": "id", "vectorFieldName": "emb",
		"params": map[string]any{"consistencyLevel": "Strong"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.do(context.Background(), "/collections/drop", map[string]any{"collectionName": "live"}, nil)
	})

	if err := v.Upsert(ctx, "live", []Point{
		{ID: 1, Vector: []float64{1, 0, 0}, Payload: map[string]any{"lang": "en"}},
		{ID: 2, Vector: []float64{0.9, 0.1, 0}, Payload: map[string]any{"lang": "en"}},
		{ID: 3, Vector: []float64{0, 1, 0}, Payload: map[string]any{"lang": "tr"}},
	}); err != nil {
		t.Fatal(err)
	}

	liveFlow(t, v, 1, json.RawMessage(`"lang == \"en\""`), json.RawMessage(`"lang == \"tr\""`))

	if err := v.Delete(ctx, "live", []any{1.0}, nil); err != nil {
		t.Fatal(err)
	}
}

func testSearchLive(t *testing.T, env, dbType string) {
	c := liveConn(t, env, dbType)
	ctx := context.Background()

	v, err := OpenVector(c, os.Getenv(env+"_KEY"))
	if err != nil {
		t.Fatal(err)
	}

	s := v.(*search)
	_ = s.do(ctx, http.MethodDelete, "/live", nil, nil)

	vector := map[string]any{"type": "dense_vector", "dims": 3, "similarity": "cosine"}
	settings := map[string]any{}

	if dbType == "opensearch" {
		vector = map[string]any{"type": "knn_vector", "dimension": 3, "space_type": "cosinesimil"}
		settings = map[string]any{"index": map[string]any{"knn": true}}
	}

	if err := s.do(ctx, http.MethodPut, "/live", map[string]any{
		"settings": settings,
		"mappings": map[string]any{"properties": map[string]any{"emb": vector, "lang": map[string]any{"type": "keyword"}}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.do(context.Background(), http.MethodDelete, "/live", nil, nil) })

	if err := v.Upsert(ctx, "live", []Point{
		{ID: "a", Vector: []float64{1, 0, 0}, Payload: map[string]any{"lang": "en"}},
		{ID: "b", Vector: []float64{0.9, 0.1, 0}, Payload: map[string]any{"lang": "en"}},
		{ID: "c", Vector: []float64{0, 1, 0}, Payload: map[string]any{"lang": "tr"}},
	}); err != nil {
		t.Fatal(err)
	}

	liveFlow(t, v, "a", json.RawMessage(`{"term":{"lang":"en"}}`), json.RawMessage(`{"term":{"lang":"tr"}}`))

	if err := v.Delete(ctx, "live", []any{"a"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestElasticsearchLive(t *testing.T) {
	testSearchLive(t, "DATAPORT_TEST_ELASTICSEARCH", "elasticsearch")
}

func TestOpenSearchLive(t *testing.T) { testSearchLive(t, "DATAPORT_TEST_OPENSEARCH", "opensearch") }

func TestChromaLive(t *testing.T) {
	c := liveConn(t, "DATAPORT_TEST_CHROMA", "chroma")
	ctx := context.Background()

	v, err := OpenVector(c, os.Getenv("DATAPORT_TEST_CHROMA_KEY"))
	if err != nil {
		t.Fatal(err)
	}

	ch := v.(*chroma)
	_ = ch.do(ctx, http.MethodDelete, "/collections/live", nil, nil)

	if err := ch.do(ctx, http.MethodPost, "/collections", map[string]any{"name": "live", "configuration": map[string]any{"hnsw": map[string]any{"space": "cosine"}}}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ch.do(context.Background(), http.MethodDelete, "/collections/live", nil, nil) })

	if err := v.Upsert(ctx, "live", []Point{
		{ID: "a", Vector: []float64{1, 0, 0}, Payload: map[string]any{"lang": "en", "document": "hello"}},
		{ID: "b", Vector: []float64{0.9, 0.1, 0}, Payload: map[string]any{"lang": "en"}},
		{ID: "c", Vector: []float64{0, 1, 0}, Payload: map[string]any{"lang": "tr"}},
	}); err != nil {
		t.Fatal(err)
	}

	page, err := v.Scroll(ctx, "live", ScrollRequest{Limit: 1, Filter: json.RawMessage(`{"lang":"en"}`)})
	if err != nil || len(page.Points) != 1 || page.Points[0].Payload["document"] != "hello" {
		t.Fatalf("document: %+v %v", page, err)
	}

	liveFlow(t, v, "a", json.RawMessage(`{"lang":"en"}`), json.RawMessage(`{"lang":"tr"}`))
}

func TestPineconeLive(t *testing.T) {
	c := liveConn(t, "DATAPORT_TEST_PINECONE", "pinecone")
	ctx := context.Background()

	v, err := OpenVector(c, os.Getenv("DATAPORT_TEST_PINECONE_KEY"))
	if err != nil {
		t.Fatal(err)
	}

	p := v.(*pinecone)
	_ = p.do(ctx, p.control, http.MethodDelete, "/indexes/live", nil, nil)

	if err := p.do(ctx, p.control, http.MethodPost, "/indexes", map[string]any{
		"name": "live", "dimension": 3, "metric": "cosine", "spec": map[string]any{"serverless": map[string]any{"cloud": "aws", "region": "us-east-1"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.do(context.Background(), p.control, http.MethodDelete, "/indexes/live", nil, nil) })

	for _, coll := range []string{"live", "live/ns1"} {
		if err := v.Upsert(ctx, coll, []Point{
			{ID: "a", Vector: []float64{1, 0, 0}, Payload: map[string]any{"lang": "en"}},
			{ID: "b", Vector: []float64{0.9, 0.1, 0}, Payload: map[string]any{"lang": "en"}},
			{ID: "c", Vector: []float64{0, 1, 0}, Payload: map[string]any{"lang": "tr"}},
		}); err != nil {
			t.Fatal(err)
		}
	}

	list, err := v.Collections(ctx)
	if err != nil || len(list) != 2 || list[1].Name != "live/ns1" {
		t.Fatalf("collections: %v %v", list, err)
	}

	col, err := v.Collection(ctx, "live/ns1")
	if err != nil || *col.Points != 3 || col.Vectors[0].Size != 3 {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := v.Scroll(ctx, "live/ns1", ScrollRequest{Limit: 2})
	if err != nil || len(page.Points) != 2 || page.Next == nil {
		t.Fatalf("scroll: %+v %v", page, err)
	}

	next, err := v.Scroll(ctx, "live/ns1", ScrollRequest{Limit: 2, Offset: page.Next, WithVectors: true})
	if err != nil || len(next.Points) != 1 || next.Points[0].Vector == nil {
		t.Fatalf("second page: %+v %v", next, err)
	}

	hits, err := v.Search(ctx, "live", SearchRequest{ID: "a", Limit: 3, Filter: json.RawMessage(`{"lang":{"$eq":"tr"}}`)})
	if err != nil || len(hits) != 1 || hits[0].ID != "c" {
		t.Fatalf("search by id with filter: %+v %v", hits, err)
	}

	if _, err := v.Count(ctx, "live", json.RawMessage(`{"lang":"en"}`)); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("count with filter: %v", err)
	}

	if err := v.Delete(ctx, "live/ns1", []any{"a"}, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := v.Collection(ctx, "nope"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("missing index: %v", err)
	}
}
