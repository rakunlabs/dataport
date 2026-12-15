package server

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/store"
)

// liveAddr reads the host and port of a database to test against from env,
// or skips the test.
func liveAddr(t *testing.T, env string) (string, int) {
	t.Helper()

	addr := os.Getenv(env)
	if addr == "" {
		t.Skip(env + " is not set")
	}

	host, portText, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portText)

	return host, port
}

// apiCaller calls the API as alice, returning the status and the JSON
// answer.
func apiCaller(t *testing.T, env *mcpEnv) func(method, path string, body any) (int, map[string]any) {
	t.Helper()

	session, err := env.srv.auth.CreateSession(context.Background(), env.alice.ID, "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	return func(method, path string, body any) (int, map[string]any) {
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
}

// mcpToolCaller calls MCP tools as alice, returning a tool error's text and
// the structured answer.
func mcpToolCaller(t *testing.T, env *mcpEnv) func(name string, args map[string]any) (string, map[string]any) {
	t.Helper()

	ctx := context.Background()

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

	return func(name string, args map[string]any) (string, map[string]any) {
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
}
