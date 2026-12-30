package notebook

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"html"
	"iter"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	starlarkjson "go.starlark.net/lib/json"
	starlarkmath "go.starlark.net/lib/math"
	starlarktime "go.starlark.net/lib/time"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// Limits of the values a program hands over. The run's time limit ends a
// program; its memory has no bound, so administrators turn programs on.
const (
	maxProgramCode   = 256 << 10
	maxProgramValues = 5_000_000
	maxProgramText   = 32 << 20
	maxProgramPrint  = 64 << 10
	maxProgramDepth  = 32
)

// Program is a Starlark program that defines run(ctx). It reaches nothing
// but the cells it depends on, the cells it names in Calls and, with
// Email, the addresses an administrator allows.
type Program struct {
	Code string `json:"code"`
	// Calls lists the cells ctx.run may run, so access to them is checked
	// before the run starts.
	Calls []string `json:"calls,omitempty"`
	Email bool     `json:"email,omitempty"`
}

var programOptions = &syntax.FileOptions{Set: true}

func programModules() starlark.StringDict {
	return starlark.StringDict{
		"json":  starlarkjson.Module,
		"math":  starlarkmath.Module,
		"time":  starlarktime.Module,
		"csv":   csvModule,
		"regex": regexModule,
		"html":  htmlModule,
	}
}

func (p Program) validate() error {
	if len(p.Code) > maxProgramCode {
		return errors.New("the program is too long")
	}
	f, _, err := starlark.SourceProgramOptions(programOptions, "program", p.Code, programModules().Has)
	if err != nil {
		return programError(err)
	}
	for _, s := range f.Stmts {
		if d, ok := s.(*syntax.DefStmt); ok && d.Name.Name == "run" {
			return nil
		}
	}
	return errors.New("the program must define run(ctx)")
}

// CallResult is what ctx.run gives back.
type CallResult struct {
	OK    bool
	Error string
	Rows  []map[string]any
	Count int64
}

// Email is a message a program sends.
type Email struct {
	To      []string
	Subject string
	Text    string
	// HTML is the text as HTML, shown where the reader can.
	HTML  string
	Files []EmailFile
}

type EmailFile struct{ Name, Content string }

// ProgramHost does what a program asks for. An error ends the program; a
// cell that failed is a CallResult that is not OK.
type ProgramHost interface {
	// Call runs a cell with data over the program's own; rows, when not
	// nil, are the rows a sink sends.
	Call(path string, data map[string]any, rows *[]map[string]any) (CallResult, error)
	// Batches reads a SQL cell in lists of at most size rows, while it is
	// looped over. groupBy, when set, names a column whose equal values
	// stay in one list.
	Batches(path string, data map[string]any, size int, groupBy string) iter.Seq2[[]map[string]any, error]
	Email(m Email) error
	// State takes what the program remembers: now, or once the run
	// completed.
	State(values map[string]any, now bool) error
}

// ProgramInput is what run(ctx) reads.
type ProgramInput struct {
	Data  map[string]any
	Cells map[string][]map[string]any
	User  string
	// Now is the time the program sees, fixed for the run.
	Now time.Time
	// State is what earlier runs left in ctx.state.
	State map[string]any
	// Print is told every line as it is printed; nil for nobody.
	Print func(string)
}

// UsesState reports a program that may read or write ctx.state.
func (p Program) UsesState() bool { return strings.Contains(p.Code, "state") }

// Run executes the program and returns the rows of run(ctx) and what it
// printed, which is also returned with an error.
func (p Program) Run(ctx context.Context, in ProgramInput, host ProgramHost) ([]map[string]any, []string, error) {
	var printed []string
	size := 0
	thread := &starlark.Thread{Name: "program", Print: func(_ *starlark.Thread, msg string) {
		if in.Print != nil {
			in.Print(msg)
		}
		if size += len(msg) + 1; size <= maxProgramPrint {
			printed = append(printed, msg)
		}
	}}
	starlarktime.SetNow(thread, func() (time.Time, error) { return in.Now, nil })
	stop := context.AfterFunc(ctx, func() { thread.Cancel(ctx.Err().Error()) })
	defer stop()

	globals, err := starlark.ExecFileOptions(programOptions, thread, "program", p.Code, programModules())
	if err != nil {
		return nil, printed, programError(err)
	}
	run, ok := globals["run"].(starlark.Callable)
	if !ok {
		return nil, printed, errors.New("the program must define run(ctx)")
	}
	var state programState
	arg, err := p.context(in, host, &state)
	if err != nil {
		return nil, printed, err
	}
	v, err := starlark.Call(thread, run, starlark.Tuple{arg}, nil)
	if state.err != nil {
		return nil, printed, state.err
	}
	if err != nil {
		return nil, printed, programError(err)
	}
	rows := []map[string]any{}
	if v != starlark.None {
		if rows, err = toRows(v); err != nil {
			return nil, printed, fmt.Errorf("run must return rows or None: %w", err)
		}
	}
	if p.UsesState() {
		if err := state.save(host, false); err != nil {
			return nil, printed, err
		}
	}
	return rows, printed, nil
}

// programState holds the error of a batch: a loop has no way to report one,
// so it ends the program from outside.
type programState struct {
	err error
	// kept is ctx.state.
	kept *starlark.Dict
}

func (s *programState) save(host ProgramHost, now bool) error {
	v, err := fromStarlark(s.kept)
	if err != nil {
		return fmt.Errorf("ctx.state: %w", err)
	}
	return host.State(v.(map[string]any), now)
}

// callData reads the data argument; parameters take numbers as JSON has
// them.
func callData(data *starlark.Dict) (map[string]any, error) {
	if data == nil {
		return nil, nil
	}
	v, err := fromStarlark(data)
	if err != nil {
		return nil, fmt.Errorf("data: %w", err)
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// Groups finds where the groups of rows read in order begin.
type Groups struct {
	column string
	seed   maphash.Seed
	last   string
	// seen holds hashes, as a long read may have many groups.
	seen map[uint64]struct{}
}

func NewGroups(column string) *Groups {
	return &Groups{column: column, seed: maphash.MakeSeed(), seen: map[uint64]struct{}{}}
}

// Begins reports whether row is the first of its group. A group that comes
// back after another one is an error, as its rows would be split.
func (g *Groups) Begins(row map[string]any) (bool, error) {
	v, ok := row[g.column]
	if !ok {
		return false, fmt.Errorf("group column not found: %s", g.column)
	}
	key := keyText(v)
	if len(g.seen) > 0 && key == g.last {
		return false, nil
	}
	h := maphash.String(g.seed, key)
	if _, ok := g.seen[h]; ok {
		return false, fmt.Errorf("the rows of group %s = %v are not together; order the query by %s", g.column, v, g.column)
	}
	g.seen[h] = struct{}{}
	g.last = key
	return true, nil
}

// batches is what ctx.batches gives: each loop over it reads anew.
type batches struct {
	thread *starlark.Thread
	state  *programState
	seq    iter.Seq2[[]map[string]any, error]
}

func (b *batches) String() string        { return "<batches>" }
func (b *batches) Type() string          { return "batches" }
func (b *batches) Freeze()               {}
func (b *batches) Truth() starlark.Bool  { return true }
func (b *batches) Hash() (uint32, error) { return 0, errors.New("unhashable: batches") }

func (b *batches) Iterate() starlark.Iterator {
	next, stop := iter.Pull2(b.seq)
	return &batchIterator{b, next, stop}
}

type batchIterator struct {
	*batches
	next func() ([]map[string]any, error, bool)
	stop func()
}

func (it *batchIterator) Next(p *starlark.Value) bool {
	if it.state.err != nil {
		return false
	}
	rows, err, ok := it.next()
	if !ok {
		return false
	}
	if err == nil {
		var list *starlark.List
		if list, err = fromRows(rows); err == nil {
			*p = list
			return true
		}
	}
	it.state.err = err
	it.thread.Cancel(err.Error())
	return false
}

func (it *batchIterator) Done() { it.stop() }

func (p Program) context(in ProgramInput, host ProgramHost, state *programState) (starlark.Value, error) {
	cells := starlark.NewDict(len(in.Cells))
	for path, rows := range in.Cells {
		v, err := fromRows(rows)
		if err != nil {
			return nil, err
		}
		if err := cells.SetKey(starlark.String(path), v); err != nil {
			return nil, err
		}
	}
	data, err := toStarlark(wholeNumbers(in.Data), 0)
	if err != nil {
		return nil, err
	}
	call := func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var path string
		var data *starlark.Dict
		var rows starlark.Value = starlark.None
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "cell", &path, "data?", &data, "rows?", &rows); err != nil {
			return nil, err
		}
		if !slices.Contains(p.Calls, path) {
			return nil, fmt.Errorf("cell %q is not among the cells this program may run", path)
		}
		with, err := callData(data)
		if err != nil {
			return nil, err
		}
		var given *[]map[string]any
		if rows != starlark.None {
			list, err := toRows(rows)
			if err != nil {
				return nil, fmt.Errorf("rows: %w", err)
			}
			given = &list
		}
		if state.err != nil {
			return nil, state.err
		}
		res, err := host.Call(path, with, given)
		if err != nil {
			return nil, err
		}
		list, err := fromRows(res.Rows)
		if err != nil {
			return nil, err
		}
		return starlarkstruct.FromStringDict(starlark.String("result"), starlark.StringDict{
			"ok": starlark.Bool(res.OK), "error": starlark.String(res.Error), "rows": list, "count": starlark.MakeInt64(res.Count),
		}), nil
	}
	read := func(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var path string
		var data *starlark.Dict
		size, groupBy := 1000, ""
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "cell", &path, "size?", &size, "data?", &data, "group_by??", &groupBy); err != nil {
			return nil, err
		}
		if !slices.Contains(p.Calls, path) {
			return nil, fmt.Errorf("cell %q is not among the cells this program may run", path)
		}
		if size < 1 {
			return nil, errors.New("size must be at least 1")
		}
		with, err := callData(data)
		if err != nil {
			return nil, err
		}
		return &batches{thread, state, host.Batches(path, with, size, groupBy)}, nil
	}
	email := func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var m Email
		var to starlark.Value
		var files *starlark.Dict
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "to", &to, "subject", &m.Subject, "text?", &m.Text, "attachments?", &files, "html?", &m.HTML); err != nil {
			return nil, err
		}
		if !p.Email {
			return nil, errors.New("this program may not send email; allow it in the cell's settings")
		}
		if s, ok := starlark.AsString(to); ok {
			m.To = []string{s}
		} else if list, ok := to.(starlark.Iterable); ok {
			for v := range starlark.Elements(list) {
				s, ok := starlark.AsString(v)
				if !ok {
					return nil, errors.New("to takes email addresses")
				}
				m.To = append(m.To, s)
			}
		}
		if files != nil {
			for _, item := range files.Items() {
				name, okName := starlark.AsString(item[0])
				content, okContent := starlark.AsString(item[1])
				if !okName || !okContent {
					return nil, errors.New("attachments is a dict of file names and their text")
				}
				m.Files = append(m.Files, EmailFile{name, content})
			}
		}
		if state.err != nil {
			return nil, state.err
		}
		return starlark.None, host.Email(m)
	}
	kept, err := toStarlark(in.State, 0)
	if err != nil {
		return nil, err
	}
	var ok bool
	if state.kept, ok = kept.(*starlark.Dict); !ok {
		state.kept = new(starlark.Dict)
	}
	save := func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		if err := starlark.UnpackArgs(b.Name(), args, kwargs); err != nil {
			return nil, err
		}
		if state.err != nil {
			return nil, state.err
		}
		return starlark.None, state.save(host, true)
	}
	return starlarkstruct.FromStringDict(starlark.String("ctx"), starlark.StringDict{
		"state": state.kept, "save_state": starlark.NewBuiltin("save_state", save),
		"cells": cells, "data": data, "user": starlark.String(in.User),
		"run": starlark.NewBuiltin("run", call), "batches": starlark.NewBuiltin("batches", read), "email": starlark.NewBuiltin("email", email),
	}), nil
}

// programError names the line of the program an error came from.
func programError(err error) error {
	var eval *starlark.EvalError
	if !errors.As(err, &eval) {
		return err
	}
	for i := range eval.CallStack {
		if pos := eval.CallStack.At(i).Pos; pos.Filename() == "program" {
			return fmt.Errorf("line %d: %w", pos.Line, eval.Unwrap())
		}
	}
	return err
}

// ////////////////////////////////////////////
// values

func fromRows(rows []map[string]any) (*starlark.List, error) {
	out := make([]starlark.Value, len(rows))
	for i, row := range rows {
		v, err := toStarlark(row, 0)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return starlark.NewList(out), nil
}

func toStarlark(v any, depth int) (starlark.Value, error) {
	if depth > maxProgramDepth {
		return nil, errors.New("a value is nested too deeply")
	}
	switch x := v.(type) {
	case map[string]any:
		d := starlark.NewDict(len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			item, err := toStarlark(x[k], depth+1)
			if err != nil {
				return nil, err
			}
			if err := d.SetKey(starlark.String(k), item); err != nil {
				return nil, err
			}
		}
		return d, nil
	case []any:
		out := make([]starlark.Value, len(x))
		for i, item := range x {
			var err error
			if out[i], err = toStarlark(item, depth+1); err != nil {
				return nil, err
			}
		}
		return starlark.NewList(out), nil
	case json.Number:
		return numberValue(string(x)), nil
	case uint64:
		return starlark.MakeUint64(x), nil
	}
	bound, err := bindValue(v)
	if err != nil {
		// Other driver types read as the JSON the result grid shows.
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		var plain any
		if err := dec.Decode(&plain); err != nil {
			return nil, err
		}
		return toStarlark(plain, depth+1)
	}
	switch x := bound.(type) {
	case string:
		return starlark.String(x), nil
	case []byte:
		return starlark.String(x), nil
	case bool:
		return starlark.Bool(x), nil
	case int64:
		return starlark.MakeInt64(x), nil
	case float64:
		return starlark.Float(x), nil
	case time.Time:
		return starlark.String(x.Format(time.RFC3339Nano)), nil
	}
	return starlark.None, nil
}

// numberValue keeps a number exact: whole ones have any size, and a
// decimal that a float would change stays text.
func numberValue(s string) starlark.Value {
	if !strings.ContainsAny(s, ".eE") {
		if n, ok := new(big.Int).SetString(s, 10); ok {
			return starlark.MakeBigInt(n)
		}
		return starlark.String(s)
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return starlark.String(s)
	}
	if !strings.ContainsAny(s, "eE") {
		exact, ok := new(big.Rat).SetString(s)
		shown, _ := new(big.Rat).SetString(strconv.FormatFloat(f, 'f', -1, 64))
		if !ok || shown == nil || exact.Cmp(shown) != 0 {
			return starlark.String(s)
		}
	}
	return starlark.Float(f)
}

// wholeNumbers turns the floats JSON input has for whole numbers into
// integers, so a program can count with them.
func wholeNumbers(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = wholeNumbers(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = wholeNumbers(item)
		}
		return out
	}
	return v
}

func toRows(v starlark.Value) ([]map[string]any, error) {
	list, ok := v.(starlark.Iterable)
	if _, dict := v.(*starlark.Dict); !ok || dict {
		return nil, fmt.Errorf("want a list of dicts, not %s", v.Type())
	}
	c := newReader()
	rows := []map[string]any{}
	for item := range starlark.Elements(list) {
		x, err := c.read(item, 0)
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", len(rows)+1, err)
		}
		row, ok := x.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("row %d is a %s, not a dict", len(rows)+1, item.Type())
		}
		rows = append(rows, row)
	}
	// Every row has every column, as rows of a query do.
	names := map[string]bool{}
	for _, row := range rows {
		for k := range row {
			names[k] = true
		}
	}
	if len(rows)*len(names) > maxProgramValues {
		return nil, errors.New("too many values")
	}
	for _, row := range rows {
		for k := range names {
			if _, ok := row[k]; !ok {
				row[k] = nil
			}
		}
	}
	return rows, nil
}

func fromStarlark(v starlark.Value) (any, error) { return newReader().read(v, 0) }

// reader turns program values into plain ones within a budget; the depth
// also ends lists that hold themselves.
type reader struct{ values, bytes int }

func newReader() *reader { return &reader{maxProgramValues, maxProgramText} }

func (c *reader) read(v starlark.Value, depth int) (any, error) {
	if c.values--; c.values < 0 || c.bytes < 0 {
		return nil, errors.New("the values are too large")
	}
	if depth > maxProgramDepth {
		return nil, errors.New("a value is nested too deeply")
	}
	switch x := v.(type) {
	case starlark.NoneType:
		return nil, nil
	case starlark.Bool:
		return bool(x), nil
	case starlark.String:
		c.bytes -= len(x)
		return string(x), nil
	case starlark.Int:
		if n, ok := x.Int64(); ok {
			return n, nil
		}
		return json.Number(x.String()), nil
	case starlark.Float:
		if f := float64(x); !math.IsNaN(f) && !math.IsInf(f, 0) {
			return f, nil
		}
		return nil, errors.New("a number is not finite")
	case starlarktime.Time:
		return time.Time(x).Format(time.RFC3339Nano), nil
	case *starlark.Dict:
		out := make(map[string]any, x.Len())
		for _, item := range x.Items() {
			k, ok := starlark.AsString(item[0])
			if !ok {
				return nil, errors.New("the keys of a dict must be text")
			}
			c.bytes -= len(k)
			value, err := c.read(item[1], depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = value
		}
		return out, nil
	case *starlark.List, starlark.Tuple, *starlark.Set:
		out := []any{}
		for item := range starlark.Elements(x.(starlark.Iterable)) {
			value, err := c.read(item, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, value)
		}
		return out, nil
	}
	return nil, fmt.Errorf("a %s cannot be used as a value", v.Type())
}

// ////////////////////////////////////////////
// CSV and regular expressions

// EncodeCSV writes rows with a header line. Without columns every column is
// written, by name; null is an empty field.
func EncodeCSV(rows []map[string]any, columns []string, comma rune) (string, error) {
	if len(columns) == 0 {
		names := map[string]bool{}
		for _, row := range rows {
			for k := range row {
				names[k] = true
			}
		}
		columns = slices.Sorted(maps.Keys(names))
	}
	if len(columns) == 0 {
		return "", nil
	}
	b := &strings.Builder{}
	w := csv.NewWriter(b)
	w.Comma = comma
	if err := w.Write(columns); err != nil {
		return "", err
	}
	record := make([]string, len(columns))
	for i, row := range rows {
		for j, k := range columns {
			v, ok := row[k]
			if !ok {
				return "", fmt.Errorf("row %d has no column %s", i+1, k)
			}
			record[j] = ""
			if v == nil {
				continue
			}
			text, err := scalarText(v)
			if err != nil {
				if text, err = jsonValue(v); err != nil {
					return "", err
				}
			}
			record[j] = text
		}
		if err := w.Write(record); err != nil {
			return "", err
		}
		if i%1000 == 0 {
			w.Flush()
			if b.Len() > MaxSinkBytes {
				return "", errors.New("the CSV is too large")
			}
		}
	}
	w.Flush()
	return b.String(), w.Error()
}

// DecodeCSV reads rows under a header line; every value is text.
func DecodeCSV(text string, comma rune) ([]map[string]any, error) {
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(text, "\ufeff")))
	r.Comma = comma
	records, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("the CSV cannot be read: %w", err)
	}
	rows := []map[string]any{}
	if len(records) == 0 {
		return rows, nil
	}
	seen := map[string]bool{}
	for _, name := range records[0] {
		if name == "" || seen[name] {
			return nil, errors.New("the CSV header needs a different name for every column")
		}
		seen[name] = true
	}
	for _, record := range records[1:] {
		row := make(map[string]any, len(record))
		for i, v := range record {
			row[records[0][i]] = v
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func delimiter(s string) (rune, error) {
	r := []rune(s)
	if len(r) != 1 || r[0] == '"' || r[0] == '\n' || r[0] == '\r' {
		return 0, errors.New("the delimiter must be one character")
	}
	return r[0], nil
}

var csvModule = &starlarkstruct.Module{Name: "csv", Members: starlark.StringDict{
	"encode": starlark.NewBuiltin("csv.encode", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var list starlark.Value
		var names *starlark.List
		comma := ","
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "rows", &list, "columns?", &names, "delimiter?", &comma); err != nil {
			return nil, err
		}
		sep, err := delimiter(comma)
		if err != nil {
			return nil, err
		}
		rows, err := toRows(list)
		if err != nil {
			return nil, err
		}
		var columns []string
		if names != nil {
			for v := range names.Elements() {
				s, ok := starlark.AsString(v)
				if !ok {
					return nil, errors.New("columns takes names")
				}
				columns = append(columns, s)
			}
		}
		text, err := EncodeCSV(rows, columns, sep)
		return starlark.String(text), err
	}),
	"decode": starlark.NewBuiltin("csv.decode", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var text string
		comma := ","
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "text", &text, "delimiter?", &comma); err != nil {
			return nil, err
		}
		sep, err := delimiter(comma)
		if err != nil {
			return nil, err
		}
		rows, err := DecodeCSV(text, sep)
		if err != nil {
			return nil, err
		}
		return fromRows(rows)
	}),
}}

// htmlModule lets a program put values into the HTML of an email.
var htmlModule = &starlarkstruct.Module{Name: "html", Members: starlark.StringDict{
	"escape": starlark.NewBuiltin("html.escape", func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var v starlark.Value
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, "value", &v); err != nil {
			return nil, err
		}
		text, ok := starlark.AsString(v)
		if !ok && v != starlark.None {
			text = v.String()
		}
		return starlark.String(html.EscapeString(text)), nil
	}),
}}

// Go's regular expressions take time linear in the text.
var regexModule = &starlarkstruct.Module{Name: "regex", Members: starlark.StringDict{
	"matches": regexFunc("regex.matches", false, func(re *regexp.Regexp, text, _ string) (starlark.Value, error) {
		return starlark.Bool(re.MatchString(text)), nil
	}),
	"find_all": regexFunc("regex.find_all", false, func(re *regexp.Regexp, text, _ string) (starlark.Value, error) {
		var out []starlark.Value
		for _, m := range re.FindAllString(text, 100_000) {
			out = append(out, starlark.String(m))
		}
		return starlark.NewList(out), nil
	}),
	"replace": regexFunc("regex.replace", true, func(re *regexp.Regexp, text, with string) (starlark.Value, error) {
		if len(with) > 0 && len(re.FindAllStringIndex(text, -1)) > maxProgramText/len(with) {
			return nil, errors.New("the result is too large")
		}
		return starlark.String(re.ReplaceAllLiteralString(text, with)), nil
	}),
}}

func regexFunc(name string, replace bool, f func(re *regexp.Regexp, text, with string) (starlark.Value, error)) *starlark.Builtin {
	return starlark.NewBuiltin(name, func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var pattern, text, with string
		params := []any{"pattern", &pattern, "text", &text}
		if replace {
			params = append(params, "with_text", &with)
		}
		if err := starlark.UnpackArgs(b.Name(), args, kwargs, params...); err != nil {
			return nil, err
		}
		if len(pattern) > 1000 {
			return nil, errors.New("the pattern is too long")
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
		return f(re, text, with)
	})
}
