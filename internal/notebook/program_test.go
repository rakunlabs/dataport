package notebook

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"testing"
	"time"
)

type fakeHost struct {
	calls []string
	mails []Email
	state []string
}

func (f *fakeHost) Call(path string, data map[string]any, rows *[]map[string]any) (CallResult, error) {
	b, _ := json.Marshal([]any{path, data, rows})
	f.calls = append(f.calls, string(b))
	return CallResult{OK: path != "bad", Error: "refused", Rows: []map[string]any{{"id": int64(1)}}, Count: 1}, nil
}

func (f *fakeHost) Batches(path string, data map[string]any, size int, groupBy string) iter.Seq2[[]map[string]any, error] {
	return func(yield func([]map[string]any, error) bool) {
		defer func() { f.calls = append(f.calls, "closed") }()
		for i := range 3 {
			if path == "bad" && i == 1 {
				yield(nil, errors.New("connection lost"))
				return
			}
			if !yield([]map[string]any{{"i": int64(i), "size": int64(size), "group": groupBy}}, nil) {
				return
			}
		}
	}
}

func (f *fakeHost) State(values map[string]any, now bool) error {
	b, _ := json.Marshal([]any{values, now})
	f.state = append(f.state, string(b))
	return nil
}

func (f *fakeHost) Email(m Email) error { f.mails = append(f.mails, m); return nil }

func runProgram(t *testing.T, p Program, in ProgramInput) ([]map[string]any, []string, *fakeHost, error) {
	t.Helper()
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{}
	rows, printed, err := p.Run(context.Background(), in, h)
	return rows, printed, h, err
}

func TestProgramTransformsRows(t *testing.T) {
	in := ProgramInput{Data: map[string]any{"n": 2.0}, User: "alice", Now: time.UnixMilli(0).UTC(), Cells: map[string][]map[string]any{"nodes": {
		{"id": json.Number("9007199254740993"), "name": " a ", "price": "0.10", "rate": json.Number("1.5"), "none": nil},
		{"id": json.Number("2"), "name": "b", "price": "1", "rate": json.Number("0.1234567890123456789"), "none": nil},
	}}}
	rows, printed, _, err := runProgram(t, Program{Code: `
def run(ctx):
    print("rows", len(ctx.cells["nodes"]), "of", ctx.user, time.now().year)
    out = [{"id": n["id"], "name": n["name"].strip(), "rate": n["rate"], "twice": ctx.data["n"] * 2, "none": n["none"]} for n in ctx.cells["nodes"]]
    out[1]["extra"] = {"list": [1, True, "x"]}
    return out
`}, in)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rows)
	if string(b) != `[{"extra":null,"id":9007199254740993,"name":"a","none":null,"rate":1.5,"twice":4},{"extra":{"list":[1,true,"x"]},"id":2,"name":"b","none":null,"rate":"0.1234567890123456789","twice":4}]` {
		t.Fatal(string(b))
	}
	if len(printed) != 1 || printed[0] != "rows 2 of alice 1970" {
		t.Fatal(printed)
	}
}

func TestProgramCallsAndEmail(t *testing.T) {
	p := Program{Calls: []string{"push", "bad"}, Email: true, Code: `
def run(ctx):
    r = ctx.run("push", data={"dry": False}, rows=[{"a": 1}])
    if not r.ok or r.rows[0]["id"] != 1 or r.count != 1:
        fail("push")
    if ctx.run("bad").ok:
        fail("bad")
    text = csv.encode([{"b": 'x,"y"', "a": None}], columns=["b", "a"])
    if csv.decode(text)[0]["b"] != 'x,"y"':
        fail("csv")
    if regex.replace("[0-9]+", "a1b22", "#") != "a#b#":
        fail("regex")
    ctx.email(to="a@example.com", subject="done", attachments={"r.csv": text})
`}
	rows, _, h, err := runProgram(t, p, ProgramInput{})
	if err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if len(h.calls) != 2 || h.calls[0] != `["push",{"dry":false},[{"a":1}]]` || h.calls[1] != `["bad",null,null]` {
		t.Fatal(h.calls)
	}
	if len(h.mails) != 1 || h.mails[0].To[0] != "a@example.com" || h.mails[0].Files[0].Content != "b,a\n\"x,\"\"y\"\"\",\n" {
		t.Fatalf("%+v", h.mails)
	}
	p.Email = false
	if _, _, h, err := runProgram(t, p, ProgramInput{}); err == nil || len(h.mails) != 0 {
		t.Fatal("email without permission")
	}
}

func TestProgramState(t *testing.T) {
	code := `
def run(ctx):
    print(ctx.state["n"], ctx.state.get("none", "-"))
    ctx.state["n"] += 1
    ctx.save_state()
    ctx.state.pop("old")
    ctx.state["list"] = [1, {"a": None}]
`
	var live []string
	in := ProgramInput{State: map[string]any{"n": json.Number("9007199254740993"), "old": "x"}, Print: func(s string) { live = append(live, s) }}
	_, printed, h, err := runProgram(t, Program{Code: code}, in)
	if err != nil || len(live) != 1 || live[0] != "9007199254740993 -" || len(printed) != 1 {
		t.Fatal(err, live, printed)
	}
	if want := `[{"n":9007199254740994,"old":"x"},true]|[{"list":[1,{"a":null}],"n":9007199254740994},false]`; strings.Join(h.state, "|") != want {
		t.Fatal(h.state)
	}
	// A failed program keeps only what it saved itself.
	if _, _, h, err := runProgram(t, Program{Code: "def run(ctx):\n  ctx.state['a'] = 1\n  fail('x')"}, ProgramInput{}); err == nil || len(h.state) != 0 {
		t.Fatal(err, h.state)
	}
	if _, _, _, err := runProgram(t, Program{Code: "def run(ctx):\n  ctx.state[1] = 1"}, ProgramInput{}); err == nil || !strings.Contains(err.Error(), "ctx.state") {
		t.Fatal(err)
	}
}

func TestProgramLimits(t *testing.T) {
	for name, c := range map[string][2]string{
		"call":      {"def run(ctx):\n  ctx.run('other')", "not among"},
		"not rows":  {"def run(ctx):\n  return [1]", "not a dict"},
		"itself":    {"def run(ctx):\n  a = []\n  a.append(a)\n  return [{'a': a}]", "nested too deeply"},
		"line":      {"def run(ctx):\n  x = 1\n  fail('no')", "line 3"},
		"not a num": {"def run(ctx):\n  return [{'a': float('nan')}]", "not finite"},
	} {
		if _, _, _, err := runProgram(t, Program{Code: c[0]}, ProgramInput{}); err == nil || !strings.Contains(err.Error(), c[1]) {
			t.Errorf("%s: %v", name, err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, _, err := (Program{Code: "def run(ctx):\n  for i in range(1000000000):\n    x = [i] * 10"}).Run(ctx, ProgramInput{}, &fakeHost{}); err == nil {
		t.Error("a stopped program went on")
	}
	for name, code := range map[string]string{"syntax": "def run(ctx:", "no run": "x = 1", "import": "load('x', 'y')\ndef run(ctx):\n  pass\n  z()", "open": "def run(ctx):\n  open('/etc/passwd')"} {
		if err := (Program{Code: code}).validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestProgramDocument(t *testing.T) {
	prog := func(path string, calls ...string) Cell {
		return Cell{ID: path, Path: path, Enabled: true, Program: &Program{Code: "def run(ctx):\n  pass", Calls: calls}}
	}
	push := Cell{ID: "push", Path: "push", Enabled: true, Manual: true, Write: true, Sink: &Sink{ConnectionID: "api", Method: "POST", Path: "/x", Batch: 1, Given: true}}
	d := Document{Cells: []Cell{push, prog("main", "push")}}
	d.Normalize()
	if err := d.Validate(); err != nil || !d.Cells[1].Write {
		t.Fatal(err, d.Cells[1].Write)
	}
	plan, err := d.Plan("", true)
	if err != nil || len(plan) != 1 || plan[0].Path != "main" {
		t.Fatal("a manual cell runs with the notebook", plan, err)
	}
	for name, cells := range map[string][]Cell{
		"itself":     {prog("a", "a")},
		"each other": {prog("a", "b"), prog("b", "a")},
		"missing":    {prog("a", "b")},
		"twice":      {testCell("x"), prog("a", "x", "x")},
	} {
		d := Document{Cells: cells}
		d.Normalize()
		if d.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
	push.Manual = false
	if (Document{Cells: []Cell{push}}).Validate() == nil {
		t.Error("a sink of given rows runs with the notebook")
	}
}

func TestProgramBatches(t *testing.T) {
	p := Program{Calls: []string{"big", "bad"}, Code: `
def run(ctx):
    out = []
    for rows in ctx.batches("big", size=7, group_by="g"):
        out.extend(rows)
    for rows in ctx.batches("big", group_by=None):
        break
    return out
`}
	rows, _, h, err := runProgram(t, p, ProgramInput{})
	if err != nil || len(rows) != 3 || rows[2]["i"] != int64(2) || rows[0]["size"] != int64(7) || rows[0]["group"] != "g" || len(h.calls) != 2 {
		t.Fatal(rows, err, h.calls)
	}
	// A failed read ends the program there: nothing after the loop runs.
	for _, code := range []string{
		"def run(ctx):\n  for rows in ctx.batches('bad'):\n    pass\n  ctx.run('big')",
		"def run(ctx):\n  ctx.run('big', rows=[r for b in ctx.batches('bad') for r in b])",
		"def run(ctx):\n  return [{'n': len(list(ctx.batches('bad')))}]",
	} {
		p.Code = code
		if _, _, h, err := runProgram(t, p, ProgramInput{}); err == nil || err.Error() != "connection lost" || len(h.calls) != 1 {
			t.Fatal(err, h.calls)
		}
	}
	p.Code = "def run(ctx):\n  for rows in ctx.batches('big'):\n    fail('x')"
	if _, _, h, err := runProgram(t, p, ProgramInput{}); err == nil || len(h.calls) != 1 {
		t.Fatal("the query stayed open", err, h.calls)
	}
}
