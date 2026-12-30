package notebook

import (
	"context"
	"strings"
	"testing"
)

func testSink() Sink {
	return Sink{ConnectionID: "api", Method: "POST", Path: "/v1/{{ .data.ns }}/import", Batch: 3,
		Body: `{"dry_run": {{ .data.dry }}, "nodes": {{ .rows | json }}}`}
}

func TestSinkRequests(t *testing.T) {
	ctx := context.Background()
	vars := HTTPVars{Data: map[string]any{"ns": "a/../b c", "dry": true}, User: "alice"}
	rows := []map[string]any{
		{"c": "x", "v": "1"}, {"c": "y", "v": ""}, {"c": "x", "v": "null"}, {"c": "z", "v": `"q"`}, {"c": "z", "v": nil},
	}
	s := testSink()
	s.GroupBy, s.NullValues = "c", []string{"", "null"}
	s.Headers = map[string]string{"x-user": "dataport:{{ .user }}", "X-Empty": ""}
	got, err := s.Requests(ctx, rows, vars)
	if err != nil {
		t.Fatal(err)
	}
	// x keeps its two rows together although y stands between them.
	if len(got) != 2 || got[0].Rows != 3 || got[1].Rows != 2 {
		t.Fatalf("%+v", got)
	}
	if string(got[0].Body) != `{"dry_run": true, "nodes": [{"c":"x","v":"1"},{"c":"x","v":null},{"c":"y","v":null}]}` {
		t.Fatal(string(got[0].Body))
	}
	if got[0].Path != "/v1/a%2F..%2Fb%20c/import" || got[0].Headers["X-User"] != "dataport:alice" {
		t.Fatalf("%+v", got[0])
	}
	if rows[1]["v"] != "" {
		t.Fatal("the source rows changed")
	}

	s.Batch = 1
	if _, err := s.Requests(ctx, rows, vars); err == nil || !strings.Contains(err.Error(), "more than the batch") {
		t.Fatal("a group was split", err)
	}
	s.GroupBy = "missing"
	if _, err := s.Requests(ctx, rows, vars); err == nil {
		t.Fatal("missing group column accepted")
	}
	if got, err := testSinkOf(func(s *Sink) {}).Requests(ctx, nil, vars); err != nil || len(got) != 0 {
		t.Fatal("no rows still made a request", got, err)
	}

	one := Sink{ConnectionID: "api", Method: "DELETE", Path: "/v1/{{ .row.c }}", Batch: 1}
	got, err = one.Requests(ctx, rows[:2], vars)
	if err != nil || len(got) != 2 || got[1].Path != "/v1/y" || got[1].Body != nil {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := one.Requests(ctx, []map[string]any{{"c": nil}}, vars); err == nil {
		t.Fatal("NULL went into a path")
	}
}

func testSinkOf(f func(*Sink)) Sink {
	s := testSink()
	f(&s)
	return s
}

func TestSinkBodyStaysJSON(t *testing.T) {
	s := testSinkOf(func(s *Sink) { s.Body = `{"name": {{ .data.name }}}` })
	vars := HTTPVars{Data: map[string]any{"ns": "n", "name": `x", "admin": true, "y": "<&>`}}
	got, err := s.Requests(context.Background(), []map[string]any{{"a": 1}}, vars)
	if err != nil || string(got[0].Body) != `{"name": "x\", \"admin\": true, \"y\": \"<&>"}` {
		t.Fatal(got, err)
	}
	s.Body = `{"name": "{{ .data.name }}"}`
	if _, err := s.Requests(context.Background(), []map[string]any{{"a": 1}}, vars); err == nil {
		t.Fatal("quoted value accepted")
	}
	s.Headers = map[string]string{"X-Name": "{{ .data.name }}"}
	vars.Data["name"] = "a\r\nX-Admin: 1"
	if _, err := s.Requests(context.Background(), []map[string]any{{"a": 1}}, vars); err == nil {
		t.Fatal("header line break accepted")
	}
}

func TestHTTPCellValidation(t *testing.T) {
	cell := func(f func(*Cell)) Document {
		c := Cell{ID: "s", Path: "push", Write: true, Enabled: true, Sink: &Sink{}}
		*c.Sink = testSink()
		c.Sink.From = "rows"
		f(&c)
		return Document{Cells: []Cell{c, testCell("rows")}}
	}
	d := cell(func(*Cell) {})
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	p, err := d.Plan("push", true)
	if err != nil || len(p) != 2 || p[0].Path != "rows" {
		t.Fatal("the cell sent does not run first", p, err)
	}
	for name, f := range map[string]func(*Cell){
		"read-only":  func(c *Cell) { c.Write = false },
		"free URL":   func(c *Cell) { c.Sink.Path = "https://evil.example.com/" },
		"GET":        func(c *Cell) { c.Sink.Method = "GET" },
		"no target":  func(c *Cell) { c.Sink.ConnectionID = "" },
		"batch":      func(c *Cell) { c.Sink.Batch = 0 },
		"SQL too":    func(c *Cell) { c.SQL = "select 1" },
		"two kinds":  func(c *Cell) { c.Request = &Request{Path: "/"} },
		"function":   func(c *Cell) { c.Sink.Body = `{{ env "HOME" }}` },
		"unknown":    func(c *Cell) { c.Sink.From = "nowhere" },
		"source too": func(c *Cell) { c.ConnectionID = "db" },
	} {
		if err := cell(f).Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCompareRows(t *testing.T) {
	c := Compare{Left: "service", Right: "source", Keys: []string{"id"}}
	left := []map[string]any{{"id": "7", "x": 1}, {"id": "8", "x": 2}, {"id": nil}}
	got, err := c.Rows(left, []map[string]any{{"id": int64(7)}, {"id": "null"}})
	if err != nil || len(got) != 2 || got[0]["id"] != "8" || got[1]["id"] != nil {
		t.Fatal(got, err)
	}
	if _, err := c.Rows(left, nil); err == nil {
		t.Fatal("an empty source would remove everything")
	}
	c.AllowEmpty = true
	if got, err := c.Rows(left, nil); err != nil || len(got) != 3 {
		t.Fatal(got, err)
	}
	if _, err := c.Rows(left, []map[string]any{{"other": 1}}); err == nil {
		t.Fatal("missing key column accepted")
	}
}

func TestSinkAnswerPaths(t *testing.T) {
	for path, ok := range map[string]bool{"payload.nodes": true, "created": true, "": false, "a..b": false, ".a": false} {
		if err := testSinkOf(func(s *Sink) { s.Answer = []string{path} }).validate(); (err == nil) != ok {
			t.Errorf("%q: %v", path, err)
		}
	}
}
