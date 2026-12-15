package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// fakeQdrant answers the REST calls the client makes, recording the last
// request body of each path.
func fakeQdrant(t *testing.T, key string, noQuery bool) (*store.Connection, map[string]map[string]any) {
	t.Helper()

	bodies := map[string]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("api-key") != key {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"status":{"error":"Invalid api-key"}}`))

			return
		}

		var body map[string]any
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			_ = json.Unmarshal(b, &body)
		}

		bodies[r.URL.Path] = body

		reply := func(result string) {
			_, _ = w.Write([]byte(`{"result":` + result + `,"status":"ok","time":0.001}`))
		}

		switch r.URL.Path {
		case "/collections":
			reply(`{"collections":[{"name":"docs"}]}`)
		case "/collections/docs":
			reply(`{"status":"green","points_count":2,"config":{"params":{"vectors":{"text":{"size":4,"distance":"Cosine"},"image":{"size":8,"distance":"Dot"}},
"sparse_vectors":{"bm25":{}}}},"payload_schema":{"lang":{"data_type":"keyword","points":2}}}`)
		case "/collections/missing":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("{\"status\":{\"error\":\"Not found: Collection `missing` doesn't exist!\"}}"))
		case "/collections/docs/points/scroll":
			reply(`{"points":[{"id":18446744073709551615,"payload":{"lang":"en"}}],"next_page_offset":"b1c2"}`)
		case "/collections/docs/points/query":
			if noQuery {
				w.WriteHeader(http.StatusNotFound)

				return
			}

			reply(`{"points":[{"id":1,"score":0.9,"payload":{"lang":"en"}}]}`)
		case "/collections/docs/points/search", "/collections/docs/points/recommend":
			reply(`[{"id":2,"score":0.8}]`)
		case "/collections/docs/points/count":
			reply(`{"count":2}`)
		case "/collections/docs/points", "/collections/docs/points/delete":
			if r.URL.Query().Get("wait") != "true" {
				t.Errorf("%s without wait", r.URL.Path)
			}

			reply(`{"operation_id":1,"status":"completed"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	return &store.Connection{DBType: "qdrant", Host: u.Hostname(), Port: port, Options: map[string]string{}}, bodies
}

func TestQdrant(t *testing.T) {
	c, bodies := fakeQdrant(t, "secret", false)
	ctx := context.Background()

	v, err := OpenVector(c, "secret")
	if err != nil {
		t.Fatal(err)
	}

	list, err := v.Collections(ctx)
	if err != nil || len(list) != 1 || list[0].Name != "docs" {
		t.Fatalf("collections: %v %v", list, err)
	}

	col, err := v.Collection(ctx, "docs")
	if err != nil {
		t.Fatal(err)
	}

	if *col.Points != 2 || len(col.Vectors) != 3 || col.Vectors[0].Name != "bm25" || !col.Vectors[0].Sparse ||
		col.Vectors[2].Name != "text" || col.Vectors[2].Size != 4 || col.Payload[0].Type != "keyword" {
		t.Fatalf("collection: %+v", col)
	}

	if _, err := v.Collection(ctx, "missing"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("missing collection: %v", err)
	}

	page, err := v.Scroll(ctx, "docs", ScrollRequest{Limit: 5, Filter: json.RawMessage(`{"must":[{"key":"lang","match":{"value":"en"}}]}`)})
	if err != nil {
		t.Fatal(err)
	}

	// A uint64 id comes back whole.
	if b, _ := json.Marshal(page.Points[0].ID); string(b) != "18446744073709551615" || page.Next != "b1c2" {
		t.Fatalf("scroll: %s %v", b, page.Next)
	}

	if bodies["/collections/docs/points/scroll"]["filter"] == nil {
		t.Fatal("scroll sent no filter")
	}

	hits, err := v.Search(ctx, "docs", SearchRequest{Vector: []float64{1, 0, 0, 0}, Using: "text", Limit: 3})
	if err != nil || len(hits) != 1 || *hits[0].Score != 0.9 {
		t.Fatalf("search: %v %v", hits, err)
	}

	if q := bodies["/collections/docs/points/query"]; q["using"] != "text" || q["limit"] != float64(3) {
		t.Fatalf("query body: %v", q)
	}

	if n, err := v.Count(ctx, "docs", nil); err != nil || n != 2 {
		t.Fatalf("count: %d %v", n, err)
	}

	if err := v.Upsert(ctx, "docs", []Point{{ID: 3, Vector: []float64{1, 2, 3, 4}, Payload: map[string]any{"lang": "tr"}}}); err != nil {
		t.Fatal(err)
	}

	if err := v.Delete(ctx, "docs", []any{3}, nil); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenVector(c, "wrong"); err != nil {
		t.Fatal(err)
	}

	bad, _ := OpenVector(c, "wrong")

	var connErr *engine.ConnError
	if _, err := bad.Collections(ctx); !errors.As(err, &connErr) || !connErr.Auth {
		t.Fatalf("wrong key: %v", err)
	}
}

func TestQdrantOldServer(t *testing.T) {
	c, bodies := fakeQdrant(t, "", true)
	ctx := context.Background()
	v, _ := OpenVector(c, "")

	hits, err := v.Search(ctx, "docs", SearchRequest{Vector: []float64{1, 0, 0, 0}, Using: "text", Limit: 3})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search: %v %v", hits, err)
	}

	if vec, _ := bodies["/collections/docs/points/search"]["vector"].(map[string]any); vec["name"] != "text" {
		t.Fatalf("search body: %v", bodies["/collections/docs/points/search"])
	}

	if _, err := v.Search(ctx, "docs", SearchRequest{ID: 7, Limit: 3}); err != nil {
		t.Fatal(err)
	}

	if p, _ := bodies["/collections/docs/points/recommend"]["positive"].([]any); len(p) != 1 {
		t.Fatalf("recommend body: %v", bodies["/collections/docs/points/recommend"])
	}
}

func TestVectorChecks(t *testing.T) {
	if err := CheckSearch(&SearchRequest{}); err == nil {
		t.Fatal("search without a query passed")
	}

	r := SearchRequest{Vector: []float64{1}, Limit: 5000}
	if err := CheckSearch(&r); err != nil || r.Limit != MaxLimit {
		t.Fatalf("limit %d %v", r.Limit, err)
	}

	if err := CheckSearch(&SearchRequest{Vector: []float64{1}, Filter: json.RawMessage(`[1]`)}); err == nil {
		t.Fatal("array filter passed")
	}

	if err := CheckPoints([]Point{{ID: -1.0, Vector: []float64{1}}}); err == nil {
		t.Fatal("negative id passed")
	}

	if err := CheckPoints([]Point{{ID: "8c1b0c5e-6f4c-4c39-9a5e-3c1c7e0b9a11"}}); err == nil {
		t.Fatal("point without vector passed")
	}

	if err := CheckDelete(nil, nil); err == nil {
		t.Fatal("delete of nothing passed")
	}

	if err := CheckDelete([]any{1.0}, json.RawMessage(`{"must":[]}`)); err == nil {
		t.Fatal("delete by ids and filter passed")
	}

	if err := engine.CheckConnection(&store.Connection{DBType: "qdrant"}); err == nil {
		t.Fatal("qdrant without host passed")
	}

	if err := engine.CheckConnection(&store.Connection{DBType: "qdrant", Host: "q", Options: map[string]string{"ssl": "x"}}); err == nil {
		t.Fatal("unknown ssl passed")
	}

	if _, err := engine.GetDriver("qdrant"); !errors.Is(err, engine.ErrNotSQL) {
		t.Fatalf("sql driver for qdrant: %v", err)
	}
}
