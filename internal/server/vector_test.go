package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/store"
)

// A Qdrant connection is browsed and changed through the vector routes and
// tools under the grants of the SQL ones: read-only grants and agents
// without write access are refused, production asks first, the SQL routes
// refuse it, and every call is logged.
func TestVector(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	var (
		mu      sync.Mutex
		writes  []string
		lastKey string
	)

	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastKey = r.Header.Get("api-key")
		mu.Unlock()

		body, _ := io.ReadAll(r.Body)
		reply := func(result string) { _, _ = w.Write([]byte(`{"result":` + result + `,"status":"ok"}`)) }

		switch r.URL.Path {
		case "/collections":
			reply(`{"collections":[{"name":"docs"}]}`)
		case "/collections/docs":
			reply(`{"status":"green","points_count":1,"config":{"params":{"vectors":{"size":2,"distance":"Cosine"}}}}`)
		case "/collections/docs/points/scroll":
			reply(`{"points":[{"id":1,"payload":{"lang":"en"}}],"next_page_offset":null}`)
		case "/collections/docs/points/query":
			reply(`{"points":[{"id":1,"score":0.5}]}`)
		case "/collections/docs/points", "/collections/docs/points/delete":
			mu.Lock()
			writes = append(writes, r.URL.Path+" "+string(body))
			mu.Unlock()
			reply(`{"status":"completed"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.Close)

	u, _ := url.Parse(fake.URL)
	port, _ := strconv.Atoi(u.Port())

	pw, _ := env.srv.cipher.Encrypt("qkey")

	vec := &store.Connection{Name: "vectors", DBType: "qdrant", Host: u.Hostname(), Port: port, PasswordEnc: pw,
		Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
	prod := &store.Connection{Name: "vectors-prod", DBType: "qdrant", Host: u.Hostname(), Port: port, PasswordEnc: pw, Production: true,
		Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}
	ro := &store.Connection{Name: "vectors-ro", DBType: "qdrant", Host: u.Hostname(), Port: port, PasswordEnc: pw, ReadOnly: true,
		Access: []store.Access{{SubjectType: "user", SubjectID: env.alice.ID}}}

	for _, c := range []*store.Connection{vec, prod, ro} {
		if err := env.st.CreateConnection(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	session, err := env.srv.auth.CreateSession(ctx, env.alice.ID, "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	do := func(method, path string, body any) (int, map[string]any) {
		t.Helper()

		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = strings.NewReader(string(b))
		}

		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: cookieName, Value: session})

		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, req)

		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)

		return w.Code, out
	}

	base := "/api/v1/connections/" + vec.ID + "/vector/"

	if code, _ := do("GET", base+"collections", nil); code != http.StatusOK || lastKey != "qkey" {
		t.Fatalf("collections: %d, key %q", code, lastKey)
	}

	if code, out := do("GET", base+"collection?collection=docs", nil); code != http.StatusOK || out["points"] != float64(1) {
		t.Fatalf("collection: %d %v", code, out)
	}

	// A name with a slash, as Pinecone's index/namespace, reaches the handler.
	if code, out := do("GET", base+"collection?collection=a%2Fb", nil); code != http.StatusBadRequest || out["message"] == nil {
		t.Fatalf("slash in a name: %d %v", code, out)
	}

	if code, out := do("POST", base+"scroll?collection=docs", map[string]any{"limit": 10}); code != http.StatusOK || len(out["points"].([]any)) != 1 {
		t.Fatalf("scroll: %d %v", code, out)
	}

	if code, out := do("POST", base+"search?collection=docs", map[string]any{"vector": []float64{1, 0}}); code != http.StatusOK || len(out["points"].([]any)) != 1 {
		t.Fatalf("search: %d %v", code, out)
	}

	if code, _ := do("POST", base+"search?collection=docs", map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("search without a query: %d", code)
	}

	point := map[string]any{"points": []any{map[string]any{"id": 5, "vector": []float64{1, 0}}}}

	if code, out := do("POST", base+"upsert?collection=docs", point); code != http.StatusOK || out["written"] != float64(1) {
		t.Fatalf("upsert: %d %v", code, out)
	}

	roBase := "/api/v1/connections/" + ro.ID + "/vector/"
	if code, _ := do("POST", roBase+"upsert?collection=docs", point); code != http.StatusForbidden {
		t.Fatalf("upsert on a read-only connection: %d", code)
	}

	prodBase := "/api/v1/connections/" + prod.ID + "/vector/"
	if code, out := do("POST", prodBase+"delete?collection=docs", map[string]any{"ids": []any{5}}); code != http.StatusConflict || out["confirmation_required"] != true {
		t.Fatalf("unconfirmed delete on production: %d %v", code, out)
	}

	if code, _ := do("POST", prodBase+"delete?collection=docs", map[string]any{"ids": []any{5}, "confirm": true}); code != http.StatusOK {
		t.Fatalf("confirmed delete: %d", code)
	}

	if len(writes) != 2 {
		t.Fatalf("writes reached qdrant: %v", writes)
	}

	if code, out := do("POST", "/api/v1/connections/"+vec.ID+"/query", map[string]any{"sql": "select 1"}); code != http.StatusBadRequest ||
		!strings.Contains(out["message"].(string), "does not run SQL") {
		t.Fatalf("sql on qdrant: %d %v", code, out)
	}

	logs, err := env.st.ListQueryLog(ctx, store.QueryLogFilter{ConnectionID: vec.ID})
	if err != nil {
		t.Fatal(err)
	}

	calls := 0
	for _, l := range logs {
		if strings.HasPrefix(l.SQL, "scroll docs") || strings.HasPrefix(l.SQL, "search docs") || strings.HasPrefix(l.SQL, "upsert docs") {
			calls++
		}
	}

	if calls != 3 {
		t.Fatalf("logged %d vector calls, want scroll, search and upsert", calls)
	}

	// Agents: reads by default, writes only where allowed.
	raw, h, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: h}); err != nil {
		t.Fatal(err)
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)

	s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   env.httpSrv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: raw, next: http.DefaultTransport}},
		MaxRetries: -1,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	call := func(name string, args map[string]any) (string, map[string]any) {
		t.Helper()

		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		var out map[string]any
		if res.StructuredContent != nil {
			b, _ := json.Marshal(res.StructuredContent)
			_ = json.Unmarshal(b, &out)
		}

		if res.IsError && len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				return tc.Text, out
			}
		}

		return "", out
	}

	_, out := call("dataport_list_connections", nil)
	kinds := map[string]any{}
	for _, c := range out["connections"].([]any) {
		m := c.(map[string]any)
		kinds[m["name"].(string)] = m["kind"]
	}

	if kinds["vectors"] != "vector" || kinds["shop"] != "sql" {
		t.Fatalf("kinds: %v", kinds)
	}

	if msg, out := call("dataport_vector_search", map[string]any{"connection": "vectors", "collection": "docs", "vector": []float64{1, 0}}); msg != "" ||
		len(out["points"].([]any)) != 1 {
		t.Fatalf("search: %s %v", msg, out)
	}

	if msg, _ := call("dataport_vector_collections", map[string]any{"connection": "shop"}); !strings.Contains(msg, "use dataport_query") {
		t.Fatalf("vector tool on sql: %s", msg)
	}

	if msg, _ := call("dataport_query", map[string]any{"connection": "vectors", "sql": "select 1"}); !strings.Contains(msg, "vector_") {
		t.Fatalf("sql tool on vector: %s", msg)
	}

	if msg, out := call("dataport_vector_upsert", map[string]any{"connection": "vectors", "collection": "docs",
		"points": []any{map[string]any{"id": 6, "vector": []float64{0, 1}}}}); msg != "" || out["written"] != float64(1) {
		t.Fatalf("upsert: %s %v", msg, out)
	}

	// This client cannot ask the user, so production changes are refused.
	if msg, _ := call("dataport_vector_delete", map[string]any{"connection": "vectors-prod", "collection": "docs", "ids": []any{6}}); !strings.Contains(msg, "production") {
		t.Fatalf("delete on production: %s", msg)
	}

	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPRead}); err != nil {
		t.Fatal(err)
	}

	if msg, _ := call("dataport_vector_delete", map[string]any{"connection": "vectors", "collection": "docs", "ids": []any{6}}); !strings.Contains(msg, "only read") {
		t.Fatalf("delete with read access: %s", msg)
	}

	if len(writes) != 3 {
		t.Fatalf("writes reached qdrant: %v", writes)
	}
}
