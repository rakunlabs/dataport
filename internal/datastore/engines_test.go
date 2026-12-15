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
	"strings"
	"testing"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func fakeServer(t *testing.T, handler func(path string, body map[string]any, r *http.Request) (int, string)) *store.Connection {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if b, _ := io.ReadAll(r.Body); len(b) > 0 {
			_ = json.Unmarshal(b, &body)
			if body == nil {
				body = map[string]any{"raw": string(b)}
			}
		}

		status, reply := handler(r.URL.Path, body, r)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)

	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())

	return &store.Connection{Host: u.Hostname(), Port: port, Options: map[string]string{}}
}

func TestMilvus(t *testing.T) {
	ctx := context.Background()

	var last = map[string]map[string]any{}

	c := fakeServer(t, func(path string, body map[string]any, r *http.Request) (int, string) {
		last[path] = body

		if r.Header.Get("Authorization") != "Bearer root:Milvus" {
			return 200, `{"code":1800,"message":"User hasn't authenticated"}`
		}

		switch path {
		case "/v2/vectordb/collections/list":
			return 200, `{"code":0,"data":["b","a"]}`
		case "/v2/vectordb/collections/describe":
			return 200, `{"code":0,"data":{"fields":[{"name":"pk","type":"Int64","primaryKey":true},{"name":"emb","type":"FloatVector","params":[{"key":"dim","value":"3"}]},
{"name":"lang","type":"VarChar"}],"indexes":[{"fieldName":"emb","metricType":"COSINE"}],"load":"LoadStateLoaded"}}`
		case "/v2/vectordb/collections/get_stats":
			return 200, `{"code":0,"data":{"rowCount":2}}`
		case "/v2/vectordb/entities/query":
			if f, _ := body["outputFields"].([]any); len(f) == 1 && f[0] == "count(*)" {
				return 200, `{"code":0,"data":[{"count(*)":2}]}`
			}

			return 200, `{"code":0,"data":[{"pk":9007199254740993,"emb":[1,0,0],"lang":"en","extra":1}]}`
		case "/v2/vectordb/entities/get":
			return 200, `{"code":0,"data":[{"pk":1,"emb":[0,1,0]}]}`
		case "/v2/vectordb/entities/search":
			return 200, `{"code":0,"data":[{"pk":1,"distance":0.97,"lang":"en"}]}`
		case "/v2/vectordb/entities/upsert", "/v2/vectordb/entities/delete":
			return 200, `{"code":0,"data":{}}`
		}

		return 404, "404 page not found"
	})
	c.DBType, c.Username, c.Database = "milvus", "root", "shop"

	v, err := OpenVector(c, "Milvus")
	if err != nil {
		t.Fatal(err)
	}

	list, err := v.Collections(ctx)
	if err != nil || len(list) != 2 || list[0].Name != "a" || last["/v2/vectordb/collections/list"]["dbName"] != "shop" {
		t.Fatalf("collections: %v %v", list, err)
	}

	col, err := v.Collection(ctx, "a")
	if err != nil || *col.Points != 2 || col.Status != "Loaded" || col.Vectors[0].Size != 3 || col.Vectors[0].Distance != "COSINE" {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := v.Scroll(ctx, "a", ScrollRequest{Limit: 1, Filter: json.RawMessage(`"lang == \"en\""`)})
	if err != nil || len(page.Points) != 1 || page.Next != 1 {
		t.Fatalf("scroll: %+v %v", page, err)
	}

	p := page.Points[0]
	if b, _ := json.Marshal(p.ID); string(b) != "9007199254740993" || p.Vector != nil || p.Payload["lang"] != "en" || p.Payload["emb"] != nil {
		t.Fatalf("point: %+v", p)
	}

	if last["/v2/vectordb/entities/query"]["filter"] != `lang == "en"` {
		t.Fatalf("filter sent: %v", last["/v2/vectordb/entities/query"])
	}

	if _, err := v.Scroll(ctx, "a", ScrollRequest{Limit: 1, Filter: json.RawMessage(`{"must":[]}`)}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("object filter: %v", err)
	}

	hits, err := v.Search(ctx, "a", SearchRequest{ID: 1.0, Limit: 3})
	if err != nil || len(hits) != 1 || *hits[0].Score != 0.97 {
		t.Fatalf("search: %+v %v", hits, err)
	}

	if s := last["/v2/vectordb/entities/search"]; s["annsField"] != "emb" || len(s["data"].([]any)) != 1 {
		t.Fatalf("search body: %v", s)
	}

	if n, err := v.Count(ctx, "a", nil); err != nil || n != 2 {
		t.Fatalf("count: %d %v", n, err)
	}

	if err := v.Upsert(ctx, "a", []Point{{ID: 5, Vector: []any{1.0, 2.0, 3.0}, Payload: map[string]any{"lang": "tr"}}}); err != nil {
		t.Fatal(err)
	}

	row := last["/v2/vectordb/entities/upsert"]["data"].([]any)[0].(map[string]any)
	if row["pk"] != float64(5) || row["emb"] == nil || row["lang"] != "tr" {
		t.Fatalf("upsert row: %v", row)
	}

	if err := v.Delete(ctx, "a", []any{5.0, 6.0}, nil); err != nil || last["/v2/vectordb/entities/delete"]["filter"] != "pk in [5,6]" {
		t.Fatalf("delete: %v %v", err, last["/v2/vectordb/entities/delete"])
	}

	bad, _ := OpenVector(c, "wrong")

	var connErr *engine.ConnError
	if _, err := bad.Collections(ctx); !errors.As(err, &connErr) || !connErr.Auth {
		t.Fatalf("wrong password: %v", err)
	}
}

func TestSearchEngines(t *testing.T) {
	for _, typ := range []string{"elasticsearch", "opensearch"} {
		t.Run(typ, func(t *testing.T) {
			ctx := context.Background()

			var last = map[string]map[string]any{}

			c := fakeServer(t, func(path string, body map[string]any, r *http.Request) (int, string) {
				last[path] = body

				if r.Header.Get("Authorization") != "ApiKey k" {
					return 401, `{"error":"unauthorized"}`
				}

				switch path {
				case "/_cat/indices":
					return 200, `[{"index":"docs"},{"index":".kibana"}]`
				case "/_cat/indices/docs":
					return 200, `[{"health":"green","docs.count":"2"}]`
				case "/docs/_mapping":
					return 200, `{"docs":{"mappings":{"properties":{"emb":{"type":"dense_vector","dims":3,"similarity":"cosine"},
"meta":{"properties":{"lang":{"type":"keyword"}}},"title":{"type":"text"}}}}}`
				case "/missing/_mapping":
					return 404, `{"error":{"type":"index_not_found_exception","reason":"no such index [missing]"},"status":404}`
				case "/docs/_search":
					return 200, `{"hits":{"hits":[{"_id":"a1","_score":0.9,"_source":{"title":"hi","meta":{"lang":"en"}}}]}}`
				case "/docs/_doc/a1":
					return 200, `{"found":true,"_source":{"emb":[1,0,0]}}`
				case "/docs/_count":
					return 200, `{"count":2}`
				case "/_bulk":
					if !strings.Contains(r.Header.Get("Content-Type"), "ndjson") {
						return 400, `{"error":"bad content type"}`
					}

					return 200, `{"errors":false,"items":[]}`
				case "/docs/_delete_by_query":
					return 200, `{"deleted":1}`
				}

				return 404, `{"error":"no handler"}`
			})
			c.DBType = typ

			v, err := OpenVector(c, "k")
			if err != nil {
				t.Fatal(err)
			}

			list, err := v.Collections(ctx)
			if err != nil || len(list) != 1 || list[0].Name != "docs" {
				t.Fatalf("collections: %v %v", list, err)
			}

			col, err := v.Collection(ctx, "docs")
			if err != nil || *col.Points != 2 || col.Status != "green" || col.Vectors[0].Name != "emb" || col.Vectors[0].Size != 3 ||
				col.Payload[0].Name != "meta.lang" {
				t.Fatalf("collection: %+v %v", col, err)
			}

			if _, err := v.Collection(ctx, "missing"); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "no such index") {
				t.Fatalf("missing index: %v", err)
			}

			page, err := v.Scroll(ctx, "docs", ScrollRequest{Limit: 1, Filter: json.RawMessage(`{"term":{"meta.lang":"en"}}`)})
			if err != nil || len(page.Points) != 1 || page.Points[0].ID != "a1" || page.Points[0].Score != nil || page.Next != 1 {
				t.Fatalf("scroll: %+v %v", page, err)
			}

			if src := last["/docs/_search"]["_source"].(map[string]any); src["excludes"].([]any)[0] != "emb" {
				t.Fatalf("scroll body: %v", last["/docs/_search"])
			}

			hits, err := v.Search(ctx, "docs", SearchRequest{ID: "a1", Limit: 3, Filter: json.RawMessage(`{"term":{"meta.lang":"en"}}`)})
			if err != nil || len(hits) != 1 || *hits[0].Score != 0.9 {
				t.Fatalf("search: %+v %v", hits, err)
			}

			body := last["/docs/_search"]
			if typ == "opensearch" {
				knn := body["query"].(map[string]any)["knn"].(map[string]any)["emb"].(map[string]any)
				if knn["k"] != float64(3) || knn["filter"] == nil {
					t.Fatalf("knn query: %v", body)
				}
			} else if knn := body["knn"].(map[string]any); knn["field"] != "emb" || knn["num_candidates"] != float64(100) {
				t.Fatalf("knn: %v", body)
			}

			if n, err := v.Count(ctx, "docs", nil); err != nil || n != 2 {
				t.Fatalf("count: %d %v", n, err)
			}

			if err := v.Upsert(ctx, "docs", []Point{{ID: 7.0, Vector: []any{1.0, 0.0, 0.0}, Payload: map[string]any{"title": "x"}}}); err != nil {
				t.Fatal(err)
			}

			if raw, _ := last["/_bulk"]["raw"].(string); !strings.Contains(raw, `"_id":"7"`) || !strings.Contains(raw, `"emb":[1,0,0]`) {
				t.Fatalf("bulk: %v", last["/_bulk"])
			}

			if err := v.Delete(ctx, "docs", nil, json.RawMessage(`{"term":{"title":"x"}}`)); err != nil {
				t.Fatal(err)
			}

			if _, err := v.Count(ctx, "docs", json.RawMessage(`"lang == 1"`)); !errors.Is(err, ErrBadRequest) {
				t.Fatalf("string filter: %v", err)
			}
		})
	}
}

func TestChromaAndPineconeSetup(t *testing.T) {
	v, err := openChroma(&store.Connection{Host: "c.example.com", Database: "acme/prod", Options: map[string]string{}}, "tok")
	if err != nil {
		t.Fatal(err)
	}

	ch := v.(*chroma)
	if ch.base != "/api/v2/tenants/acme/databases/prod" || ch.h.header.Get("x-chroma-token") != "tok" || ch.h.base != "http://c.example.com:8000" {
		t.Fatalf("chroma: %s %v %s", ch.base, ch.h.header, ch.h.base)
	}

	v, _ = openChroma(&store.Connection{Host: "c", Options: map[string]string{}}, "")
	if v.(*chroma).base != "/api/v2/tenants/default_tenant/databases/default_database" {
		t.Fatal(v.(*chroma).base)
	}

	v, err = openPinecone(&store.Connection{Options: map[string]string{}}, "key")
	if err != nil {
		t.Fatal(err)
	}

	p := v.(*pinecone)
	if p.control.base != "https://api.pinecone.io:443" || !p.https || p.control.header.Get("Api-Key") != "key" {
		t.Fatalf("pinecone: %s %v", p.control.base, p.control.header)
	}

	if d := p.dataPlane(pineconeIndex{Host: "ix-abc.svc.pinecone.io"}); d.base != "https://ix-abc.svc.pinecone.io" {
		t.Fatal(d.base)
	}

	if err := engine.CheckConnection(&store.Connection{DBType: "pinecone", Options: map[string]string{}}); err != nil {
		t.Fatalf("pinecone without host: %v", err)
	}

	if _, err := p.Scroll(context.Background(), "ix", ScrollRequest{Limit: 1, Filter: json.RawMessage(`{"a":1}`)}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("pinecone scroll with filter: %v", err)
	}
}
