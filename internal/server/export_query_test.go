package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A query export is checked first and returns a ticket; the download with
// the ticket streams every row of one reading statement. Writes, scripts
// and tickets that were changed or belong to someone else are refused.
func TestExportQuery(t *testing.T) {
	ctx := context.Background()
	env := newMCPEnv(t, "")

	token, err := env.srv.auth.CreateSession(ctx, env.alice.ID, "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	conns, err := env.st.ListConnections(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var shop string

	for _, c := range conns {
		if c.Name == "shop" {
			shop = c.ID
		}
	}

	path := "/api/v1/connections/" + shop + "/export-query"

	serve := func(r *http.Request) *httptest.ResponseRecorder {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: token})

		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)

		return w
	}

	check := func(sql, format string) (int, string) {
		t.Helper()

		b, _ := json.Marshal(map[string]string{"sql": sql, "format": format, "name": "my result"})
		r := httptest.NewRequest("POST", path, strings.NewReader(string(b)))
		r.Header.Set("Content-Type", "application/json")

		w := serve(r)

		var out struct {
			Ticket string `json:"ticket"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)

		return w.Code, out.Ticket
	}

	download := func(ticket string) *httptest.ResponseRecorder {
		return serve(httptest.NewRequest("GET", path+"?"+url.Values{"ticket": {ticket}}.Encode(), nil))
	}

	code, ticket := check("SELECT id FROM customers ORDER BY id", "csv")
	if code != http.StatusOK || ticket == "" {
		t.Fatalf("check: %d", code)
	}

	w := download(ticket)
	if w.Code != http.StatusOK {
		t.Fatalf("csv: %d %s", w.Code, w.Body)
	}

	if cd := w.Header().Get("Content-Disposition"); !strings.Contains(cd, "my_result.csv") {
		t.Fatalf("file name: %q", cd)
	}

	if lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n"); len(lines) < 2 || lines[0] != "id" {
		t.Fatalf("csv body: %q", w.Body)
	}

	if _, ticket := check("SELECT id FROM customers", "json"); !strings.HasPrefix(download(ticket).Body.String(), "[") {
		t.Fatal("json body")
	}

	for _, sql := range []string{"DELETE FROM customers WHERE id = 1", "SELECT 1; SELECT 2"} {
		if code, _ := check(sql, "csv"); code != http.StatusBadRequest && code != http.StatusForbidden {
			t.Fatalf("%s: %d", sql, code)
		}
	}

	if code, _ := check("SELECT 1", "xlsx"); code != http.StatusBadRequest {
		t.Fatalf("format: %d", code)
	}

	if w := download(ticket[:len(ticket)-2] + "AA"); w.Code != http.StatusBadRequest {
		t.Fatalf("changed ticket: %d", w.Code)
	}

	// Another user cannot use alice's ticket.
	other, err := env.srv.auth.CreateSession(ctx, env.bob.ID, "", "", false)
	if err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("GET", path+"?"+url.Values{"ticket": {ticket}}.Encode(), nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: other})

	w = httptest.NewRecorder()
	env.srv.mux.ServeHTTP(w, r)

	if w.Code == http.StatusOK {
		t.Fatal("another user's ticket was accepted")
	}
}
