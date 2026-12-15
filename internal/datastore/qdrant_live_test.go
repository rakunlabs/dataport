package datastore

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// TestQdrantLive runs against a real server: DATAPORT_TEST_QDRANT is
// host:port, DATAPORT_TEST_QDRANT_KEY its API key. The collection "live"
// is created with a named vector and dropped again.
func TestQdrantLive(t *testing.T) {
	addr := os.Getenv("DATAPORT_TEST_QDRANT")
	if addr == "" {
		t.Skip("DATAPORT_TEST_QDRANT is not set")
	}

	ctx := context.Background()
	key := os.Getenv("DATAPORT_TEST_QDRANT_KEY")

	host, portText, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portText)

	// A host written as a URL, as Qdrant Cloud shows it, works too.
	q, err := openQdrant(&store.Connection{DBType: "qdrant", Host: "http://" + host, Port: port, Options: map[string]string{}}, key)
	if err != nil {
		t.Fatal(err)
	}

	raw := q.(*qdrant)
	_ = raw.do(ctx, "DELETE", "/collections/live", nil, nil)

	if err := raw.do(ctx, "PUT", "/collections/live", map[string]any{"vectors": map[string]any{"text": map[string]any{"size": 3, "distance": "Cosine"}}}, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.do(context.Background(), "DELETE", "/collections/live", nil, nil) })

	if err := q.Upsert(ctx, "live", []Point{
		{ID: 1, Vector: map[string]any{"text": []float64{1, 0, 0}}, Payload: map[string]any{"lang": "en"}},
		{ID: "8c1b0c5e-6f4c-4c39-9a5e-3c1c7e0b9a11", Vector: map[string]any{"text": []float64{0, 1, 0}}, Payload: map[string]any{"lang": "tr"}},
	}); err != nil {
		t.Fatal(err)
	}

	col, err := q.Collection(ctx, "live")
	if err != nil || *col.Points != 2 || col.Vectors[0].Name != "text" || col.Vectors[0].Size != 3 {
		t.Fatalf("collection: %+v %v", col, err)
	}

	page, err := q.Scroll(ctx, "live", ScrollRequest{Limit: 1})
	if err != nil || len(page.Points) != 1 || page.Next == nil {
		t.Fatalf("scroll: %+v %v", page, err)
	}

	hits, err := q.Search(ctx, "live", SearchRequest{Vector: []float64{1, 0.1, 0}, Using: "text", Limit: 2})
	if err != nil || len(hits) != 2 || hits[0].Score == nil {
		t.Fatalf("search: %+v %v", hits, err)
	}

	hits, err = q.Search(ctx, "live", SearchRequest{ID: 1.0, Using: "text", Limit: 5})
	if err != nil || len(hits) != 1 {
		t.Fatalf("search by id: %+v %v", hits, err)
	}

	n, err := q.Count(ctx, "live", []byte(`{"must":[{"key":"lang","match":{"value":"tr"}}]}`))
	if err != nil || n != 1 {
		t.Fatalf("count: %d %v", n, err)
	}

	if err := q.Delete(ctx, "live", nil, []byte(`{"must":[{"key":"lang","match":{"value":"tr"}}]}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := q.Search(ctx, "live", SearchRequest{Vector: []float64{1, 0}, Using: "text", Limit: 2}); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("wrong vector size: %v", err)
	}

	if _, err := q.Collection(ctx, "nope"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("missing collection: %v", err)
	}

	if key != "" {
		bad, _ := openQdrant(&store.Connection{DBType: "qdrant", Host: host, Port: port}, "wrong")

		var connErr *engine.ConnError
		if _, err := bad.Collections(ctx); !errors.As(err, &connErr) || !connErr.Auth {
			t.Fatalf("wrong key: %v", err)
		}
	}
}
