package datastore

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestAPIAllowsOnlyListedRequests(t *testing.T) {
	c := &store.Connection{DBType: "http", Host: "https://api.example.com/base", Options: map[string]string{
		"allow": "POST /v1/items/*/import\nGET,DELETE /v1/open/**",
	}}
	if err := engine.CheckConnection(c); err != nil {
		t.Fatal(err)
	}

	a, err := OpenAPI(c, "secret")
	if err != nil {
		t.Fatal(err)
	}

	for _, ok := range [][2]string{
		{"POST", "/v1/items/a%20b/import"}, {"GET", "/v1/open/a/b?x=1%2F2"}, {"DELETE", "/v1/open/a"},
	} {
		if err := a.Check(ok[0], ok[1], map[string]string{"X-User": "u"}); err != nil {
			t.Errorf("%v refused: %v", ok, err)
		}
	}

	for _, bad := range [][2]string{
		{"GET", "/v1/items/a/import"}, {"POST", "/v1/items/a/b/import"}, {"POST", "/v1/items//import"},
		{"POST", "/v1/items/a%2Fb/import"}, {"GET", "/v1/open/../items"}, {"GET", "/v1/open/%2e%2e/items"},
		{"GET", "/v1/open/%252e%252e/x"}, {"GET", "/v1/open/a;b"}, {"GET", "/v1/open/a#b"}, {"GET", "/v1/open/a b"},
		{"GET", "@evil.example.com/"}, {"GET", `/v1/open/a\b`},
	} {
		if err := a.Check(bad[0], bad[1], nil); err == nil {
			t.Errorf("%v allowed", bad)
		}
	}

	if err := a.Check("GET", "/v1/open/a", map[string]string{"authorization": "x"}); err == nil {
		t.Error("a cell replaced the account")
	}

	for _, allow := range []string{"", "GET", "TRACE /x", "GET /a*", "GET /**/x", "GET x"} {
		c.Options["allow"] = allow
		if err := engine.CheckConnection(c); err == nil {
			t.Errorf("rule %q accepted", allow)
		}
	}
}

func TestAPIDoesNotFollowRedirects(t *testing.T) {
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer other.Close()

	auth := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("X-Api-Key")
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	a, err := OpenAPI(&store.Connection{DBType: "http", Host: srv.URL, Options: map[string]string{"allow": "POST /x", "auth_header": "X-Api-Key"}}, "k")
	if err != nil {
		t.Fatal(err)
	}

	res, err := a.Do(context.Background(), "POST", "/x", nil, []byte(`{}`), "application/json", 100)
	if err != nil || res.Status != http.StatusTemporaryRedirect || res.OK() || hits != 0 || auth != "k" {
		t.Fatal(res, err, hits, auth)
	}
}
