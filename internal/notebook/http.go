package notebook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"text/template/parse"
	"time"
)

// Limits of one HTTP sink. Every request is rendered before the first is
// sent, so a template error or a refused path sends nothing.
const (
	MaxSinkBatch = 10000
	// A CSV file usually holds all rows.
	MaxCSVBatch     = 1000000
	maxSinkRequests = 10000
	MaxSinkBytes    = 64 << 20
	maxHTTPTemplate = 1 << 20
	maxHTTPPath     = 8 << 10
	maxHTTPHeaders  = 20
)

// Sink sends a cell's rows to an HTTP API as JSON. The rows are those of
// the cell's SQL, or of the cell From names.
type Sink struct {
	// ConnectionID is an http connection, which fixes the address, the
	// account and the paths that may be called.
	ConnectionID string `json:"connection_id"`
	From         string `json:"from,omitempty"`
	Method       string `json:"method"`
	// Path, the header values and Body are templates with .data, .cells,
	// .user, .rows (the rows of the request) and, with Batch 1, .row.
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body"`
	// Batch is the most rows of one request.
	Batch int `json:"batch"`
	// GroupBy names a column whose equal values stay in one request.
	GroupBy string `json:"group_by,omitempty"`
	// NullValues are strings sent as JSON null.
	NullValues []string `json:"null_values,omitempty"`
	// ContinueOnError sends the remaining requests after a refused one.
	ContinueOnError bool `json:"continue_on_error,omitempty"`
	// Given takes the rows from the program that calls the cell.
	Given bool `json:"given,omitempty"`
	// Format is empty for the JSON of Body, or csv to send the rows as a
	// CSV file of Columns; no columns send all, by name.
	Format  string   `json:"format,omitempty"`
	Columns []string `json:"columns,omitempty"`
	// Answer lists the dotted paths kept of a JSON answer, such as
	// payload.nodes; none keeps the start of the answer as it came.
	Answer []string `json:"answer,omitempty"`
}

// FormatCSV sends or reads rows as CSV with a header line.
const FormatCSV = "csv"

// Request reads a cell's rows from an HTTP API with GET; the cell's
// connection is an http one.
type Request struct {
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	// Rows is the dotted path of the list in the answer, such as
	// data.items; empty takes the answer itself.
	Rows string `json:"rows,omitempty"`
	// Paging reads every page of the list; nil sends one request.
	Paging *Paging `json:"paging,omitempty"`
	// Total is the dotted path of the number of rows the API says the list
	// has; a read that ends with another number fails.
	Total string `json:"total,omitempty"`
	// Format is empty for JSON, or csv for a file with a header line.
	Format string `json:"format,omitempty"`
}

// The ways an API pages a list.
const (
	// PageNext: the answer names the next page's address at Path.
	PageNext = "next"
	// PageLink: the Link header does, as rel="next".
	PageLink = "link"
	// PageCursor: the answer holds a cursor at Path, sent back as Param.
	PageCursor = "cursor"
	// PageNumber counts Param up from Start until a page is empty.
	PageNumber = "page"
	// PageOffset sends the rows read so far, plus Start, as Param.
	PageOffset = "offset"
)

// Paging says how the pages of a list follow each other.
type Paging struct {
	Type  string `json:"type"`
	Path  string `json:"path,omitempty"`
	Param string `json:"param,omitempty"`
	Start int    `json:"start"`
}

func (p *Paging) validate() error {
	if p == nil {
		return nil
	}
	needPath, needParam := false, false
	switch p.Type {
	case PageNext:
		needPath = true
	case PageLink:
	case PageCursor:
		needPath, needParam = true, true
	case PageNumber, PageOffset:
		needParam = true
	default:
		return errors.New("unknown kind of paging")
	}
	if needPath && p.Path == "" {
		return errors.New("paging needs the place of the next page in the answer")
	}
	if needParam && (p.Param == "" || len(p.Param) > 100) {
		return errors.New("paging needs the name of a query parameter")
	}
	if p.Start < 0 {
		return errors.New("paging cannot start below 0")
	}
	return nil
}

// Check stops the run unless the cell From has between Min and Max rows. It
// passes those rows on, so a cell that takes them from the check cannot run
// without it.
type Check struct {
	From string `json:"from"`
	Min  *int   `json:"min,omitempty"`
	Max  *int   `json:"max,omitempty"`
	// Message is added to the error.
	Message string `json:"message,omitempty"`
}

func (c Check) validate() error {
	switch {
	case c.From == "":
		return errors.New("choose the cell to check")
	case c.Min == nil && c.Max == nil:
		return errors.New("a check needs a smallest or a largest number of rows")
	case c.Min != nil && *c.Min < 0, c.Max != nil && *c.Max < 0, c.Min != nil && c.Max != nil && *c.Min > *c.Max:
		return errors.New("the numbers of rows of the check do not fit")
	case len(c.Message) > 500:
		return errors.New("the message of the check is too long")
	}
	return nil
}

// Verify reports a number of rows outside the check.
func (c Check) Verify(rows int) error {
	msg := ""
	switch {
	case c.Min != nil && rows < *c.Min:
		msg = fmt.Sprintf("cell %s has %d rows, fewer than %d", c.From, rows, *c.Min)
	case c.Max != nil && rows > *c.Max:
		msg = fmt.Sprintf("cell %s has %d rows, more than %d", c.From, rows, *c.Max)
	default:
		return nil
	}
	if c.Message != "" {
		msg += ": " + c.Message
	}
	return errors.New(msg)
}

// Compare gives the rows of the cell Left that the cell Right lacks, by
// the values of Keys.
type Compare struct {
	Left  string   `json:"left"`
	Right string   `json:"right"`
	Keys  []string `json:"keys"`
	// AllowEmpty accepts a Right without rows, which returns all of Left;
	// refused by default, as an empty source would then remove everything.
	AllowEmpty bool `json:"allow_empty,omitempty"`
}

// Connections lists the connections the cell uses.
func (c Cell) Connections() []string {
	var out []string
	if c.ConnectionID != "" {
		out = append(out, c.ConnectionID)
	}
	if c.Transfer != nil {
		out = append(out, c.Transfer.ConnectionID)
	}
	if c.Sink != nil {
		out = append(out, c.Sink.ConnectionID)
	}
	return out
}

// Needs lists the cells that run before the cell: its dependencies and the
// cells it takes rows from.
func (c Cell) Needs() []string {
	out := slices.Clone(c.Dependencies)
	add := func(path string) {
		if path != "" && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	if c.Sink != nil {
		add(c.Sink.From)
	}
	if c.Compare != nil {
		add(c.Compare.Left)
		add(c.Compare.Right)
	}
	if c.Check != nil {
		add(c.Check.From)
	}
	return out
}

// Calls lists the cells the cell may run as a program.
func (c Cell) Calls() []string {
	if c.Program == nil {
		return nil
	}
	return c.Program.Calls
}

// HasSQL reports a cell that runs SQL on its connection.
func (c Cell) HasSQL() bool {
	return c.Request == nil && c.Compare == nil && c.Check == nil && c.Program == nil && (c.Transfer == nil || !c.Transfer.Given) && (c.Sink == nil || c.Sink.From == "" && !c.Sink.Given)
}

func (c Cell) validateKind() error {
	kinds := 0
	for _, set := range []bool{c.Transfer != nil, c.Sink != nil, c.Request != nil, c.Compare != nil, c.Check != nil, c.Program != nil} {
		if set {
			kinds++
		}
	}
	if kinds > 1 {
		return fmt.Errorf("cell %s can be only one of transfer, HTTP sink, HTTP source, compare, check or program", c.Path)
	}
	if !c.HasSQL() && strings.TrimSpace(c.SQL) != "" {
		return fmt.Errorf("cell %s takes no SQL", c.Path)
	}
	var err error
	switch {
	case c.Transfer != nil:
		if c.Transfer.Given && (c.ConnectionID != "" || !c.Manual) {
			return fmt.Errorf("cell %s gets its rows from a program: it takes no source connection and runs only when called", c.Path)
		}
	case c.Sink != nil:
		if !c.Write {
			return fmt.Errorf("cell %s sends data and needs write", c.Path)
		}
		if c.Sink.Given && (c.Sink.From != "" || c.ConnectionID != "" || !c.Manual) {
			return fmt.Errorf("cell %s gets its rows from a program: it takes no other source and runs only when called", c.Path)
		}
		if c.Sink.From != "" && c.ConnectionID != "" {
			return fmt.Errorf("cell %s sends the rows of %s and takes no source connection", c.Path, c.Sink.From)
		}
		err = c.Sink.validate()
	case c.Request != nil:
		if c.Write {
			return fmt.Errorf("cell %s only reads", c.Path)
		}
		if c.ConnectionID == "" {
			return fmt.Errorf("cell %s needs an HTTP connection", c.Path)
		}
		if err = validateHTTPTemplates(c.Request.Path, c.Request.Headers, ""); err == nil {
			err = c.Request.Paging.validate()
		}
		switch {
		case err != nil:
		case c.Request.Format != "" && c.Request.Format != FormatCSV:
			err = errors.New("unknown format")
		case c.Request.Format == FormatCSV && (c.Request.Paging != nil || c.Request.Rows != "" || c.Request.Total != ""):
			err = errors.New("a CSV file has no pages, list or total to read")
		}
	case c.Compare != nil:
		if c.Write || c.ConnectionID != "" {
			return fmt.Errorf("cell %s only compares and takes no connection", c.Path)
		}
		err = c.Compare.validate()
	case c.Check != nil:
		if c.Write || c.ConnectionID != "" {
			return fmt.Errorf("cell %s only checks and takes no connection", c.Path)
		}
		err = c.Check.validate()
	case c.Program != nil:
		if c.ConnectionID != "" {
			return fmt.Errorf("cell %s is a program and takes no connection", c.Path)
		}
		err = c.Program.validate()
	}
	if err != nil {
		return fmt.Errorf("cell %s: %w", c.Path, err)
	}
	return nil
}

func (s Sink) validate() error {
	if s.ConnectionID == "" {
		return errors.New("choose the HTTP connection to send to")
	}
	switch s.Method {
	case "POST", "PUT", "PATCH", "DELETE":
	default:
		return errors.New("the method must be POST, PUT, PATCH or DELETE")
	}
	most := MaxSinkBatch
	switch s.Format {
	case "":
		if len(s.Columns) > 0 {
			return errors.New("columns are for CSV")
		}
	case FormatCSV:
		most = MaxCSVBatch
		if strings.TrimSpace(s.Body) != "" {
			return errors.New("a CSV file is the whole body; leave the JSON body empty")
		}
		if len(s.Columns) > 500 {
			return errors.New("at most 500 columns")
		}
	default:
		return errors.New("unknown format")
	}
	if s.Batch < 1 || s.Batch > most {
		return fmt.Errorf("the batch must be 1-%d rows", most)
	}
	if len(s.NullValues) > 20 {
		return errors.New("at most 20 null values")
	}
	if len(s.Answer) > 20 {
		return errors.New("at most 20 fields of the answer")
	}
	for _, p := range s.Answer {
		if len(p) > 500 || slices.Contains(strings.Split(p, "."), "") {
			return fmt.Errorf("invalid field of the answer: %q", p)
		}
	}
	return validateHTTPTemplates(s.Path, s.Headers, s.Body)
}

func (c Compare) validate() error {
	if c.Left == "" || c.Right == "" || c.Left == c.Right {
		return errors.New("compare needs two different cells")
	}
	if len(c.Keys) == 0 || len(c.Keys) > 20 || slices.Contains(c.Keys, "") {
		return errors.New("compare needs 1-20 key columns")
	}
	return nil
}

func validateHTTPTemplates(path string, headers map[string]string, body string) error {
	if !strings.HasPrefix(path, "/") {
		return errors.New("the path must start with /")
	}
	_, err := compileHTTP(path, headers, body)
	return err
}

// HTTPRequest is a rendered request.
type HTTPRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    []byte            `json:"body,omitempty"`
	// ContentType is the type of Body.
	ContentType string `json:"content_type,omitempty"`
	Rows        int    `json:"rows"`
}

// HTTPVars are the values the templates of a sink or a request read.
type HTTPVars struct {
	Data  map[string]any
	Cells map[string]any
	User  string
}

func (v HTTPVars) values() map[string]any {
	return map[string]any{"data": v.Data, "cells": v.Cells, "user": v.User}
}

// Requests renders the requests that send rows. No rows send nothing.
func (s Sink) Requests(ctx context.Context, rows []map[string]any, vars HTTPVars) ([]HTTPRequest, error) {
	t, err := compileHTTP(s.Path, s.Headers, s.Body)
	if err != nil {
		return nil, err
	}
	batches, err := s.batches(s.withNulls(rows))
	if err != nil {
		return nil, err
	}
	if len(batches) > maxSinkRequests {
		return nil, fmt.Errorf("the rows need %d requests; at most %d are sent by one cell", len(batches), maxSinkRequests)
	}
	out := make([]HTTPRequest, 0, len(batches))
	total := 0
	for i, batch := range batches {
		values := vars.values()
		values["rows"] = batch
		if s.Batch == 1 {
			values["row"] = batch[0]
		}
		req, err := t.render(ctx, s.Method, values, MaxSinkBytes-total)
		if err != nil {
			return nil, fmt.Errorf("request %d: %w", i+1, err)
		}
		req.Rows = len(batch)
		if s.Format == FormatCSV {
			text, err := EncodeCSV(batch, s.Columns, ',')
			if err != nil {
				return nil, fmt.Errorf("request %d: %w", i+1, err)
			}
			req.Body, req.ContentType = []byte(text), "text/csv; charset=utf-8"
			if total+len(req.Body) > MaxSinkBytes {
				return nil, errors.New("the CSV is too large")
			}
		}
		total += len(req.Body) + len(req.Path)
		out = append(out, req)
	}
	return out, nil
}

// Render gives the GET request of an HTTP source.
func (r Request) Render(ctx context.Context, vars HTTPVars) (HTTPRequest, error) {
	t, err := compileHTTP(r.Path, r.Headers, "")
	if err != nil {
		return HTTPRequest{}, err
	}
	return t.render(ctx, "GET", vars.values(), 0)
}

func (s Sink) withNulls(rows []map[string]any) []map[string]any {
	if len(s.NullValues) == 0 {
		return rows
	}
	out := make([]map[string]any, len(rows))
	for i, row := range rows {
		m := make(map[string]any, len(row))
		for k, v := range row {
			if text, ok := v.(string); ok && slices.Contains(s.NullValues, text) {
				v = nil
			}
			m[k] = v
		}
		out[i] = m
	}
	return out
}

// batches splits rows into requests of at most Batch rows. With GroupBy
// the rows of one group stay together, also when they are not adjacent.
func (s Sink) batches(rows []map[string]any) ([][]map[string]any, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	if s.GroupBy == "" {
		return slices.Collect(slices.Chunk(rows, s.Batch)), nil
	}
	index := map[string]int{}
	var groups [][]map[string]any
	for _, row := range rows {
		v, ok := row[s.GroupBy]
		if !ok {
			return nil, fmt.Errorf("group column not found: %s", s.GroupBy)
		}
		key := keyText(v)
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], row)
	}
	var out [][]map[string]any
	var current []map[string]any
	for _, g := range groups {
		if len(g) > s.Batch {
			return nil, fmt.Errorf("group %s = %v has %d rows, more than the batch of %d; nothing was sent", s.GroupBy, g[0][s.GroupBy], len(g), s.Batch)
		}
		if len(current) > 0 && len(current)+len(g) > s.Batch {
			out = append(out, current)
			current = nil
		}
		current = append(current, g...)
	}
	return append(out, current), nil
}

// Rows gives the rows of left whose keys right lacks. Values compare as
// text, so the number 7 of a database equals the "7" of an API.
func (c Compare) Rows(left, right []map[string]any) ([]map[string]any, error) {
	key := func(cell string, row map[string]any) (string, error) {
		parts := make([]string, len(c.Keys))
		for i, k := range c.Keys {
			v, ok := row[k]
			if !ok {
				return "", fmt.Errorf("cell %s has no column %s", cell, k)
			}
			parts[i] = keyText(v)
		}
		b, err := json.Marshal(parts)
		return string(b), err
	}
	if len(right) == 0 && len(left) > 0 && !c.AllowEmpty {
		return nil, fmt.Errorf("cell %s returned no rows, so every row of %s would count as missing; allow an empty cell if that is meant", c.Right, c.Left)
	}
	known := make(map[string]bool, len(right))
	for _, row := range right {
		k, err := key(c.Right, row)
		if err != nil {
			return nil, err
		}
		known[k] = true
	}
	out := []map[string]any{}
	for _, row := range left {
		k, err := key(c.Left, row)
		if err != nil {
			return nil, err
		}
		if !known[k] {
			out = append(out, row)
		}
	}
	return out, nil
}

// keyText is a value as compared; NULL differs from every text.
func keyText(v any) string {
	if v == nil {
		return "null"
	}
	if s, err := scalarText(v); err == nil {
		return "=" + s
	}
	b, _ := json.Marshal(v)
	return "=" + string(b)
}

func scalarText(v any) (string, error) {
	bound, err := bindValue(v)
	if err != nil {
		return "", errors.New("only a text, number, boolean or date can be used here")
	}
	switch x := bound.(type) {
	case nil:
		return "", errors.New("the value is null")
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	case bool:
		return strconv.FormatBool(x), nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	case time.Time:
		return x.Format(time.RFC3339Nano), nil
	}
	return "", errors.New("unsupported value")
}

// ////////////////////////////////////////////
// templates

// What a template prints is escaped for where it lands, so a value can
// change neither the path called nor the shape of the body.
const (
	escapeURL    = "dataportURLValue"
	escapeHeader = "dataportHeaderValue"
	escapeJSON   = "json"
)

func jsonValue(v any) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func urlValue(v any) (string, error) {
	s, err := scalarText(v)
	if err != nil {
		return "", err
	}
	// Spaces as %20, which is right in a path and in a query.
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20"), nil
}

func headerValue(v any) (string, error) {
	s, err := scalarText(v)
	if err != nil {
		return "", err
	}
	if strings.ContainsFunc(s, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
		return "", errors.New("a header value cannot hold control characters")
	}
	return s, nil
}

type httpTemplates struct {
	path    *template.Template
	headers map[string]*template.Template
	body    *template.Template
}

func compileHTTP(path string, headers map[string]string, body string) (*httpTemplates, error) {
	if len(path) > maxHTTPPath || len(body) > maxHTTPTemplate {
		return nil, errors.New("the path or body template is too long")
	}
	if len(headers) > maxHTTPHeaders {
		return nil, fmt.Errorf("at most %d headers", maxHTTPHeaders)
	}
	out := &httpTemplates{headers: map[string]*template.Template{}}
	var err error
	if out.path, err = compileEscaped(path, escapeURL); err != nil {
		return nil, fmt.Errorf("path: %w", err)
	}
	for name, value := range headers {
		if name == "" || strings.ContainsFunc(name, func(r rune) bool {
			return r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
		}) {
			return nil, fmt.Errorf("invalid header name %q", name)
		}
		if len(value) > maxHTTPPath || strings.ContainsAny(value, "\r\n") {
			return nil, fmt.Errorf("invalid value of header %s", name)
		}
		if out.headers[textproto.CanonicalMIMEHeaderKey(name)], err = compileEscaped(value, escapeHeader); err != nil {
			return nil, fmt.Errorf("header %s: %w", name, err)
		}
	}
	if strings.TrimSpace(body) != "" {
		if out.body, err = compileEscaped(body, escapeJSON); err != nil {
			return nil, fmt.Errorf("body: %w", err)
		}
	}
	return out, nil
}

func compileEscaped(text, escape string) (*template.Template, error) {
	funcs := TemplateFuncs()
	funcs[escapeJSON], funcs[escapeURL], funcs[escapeHeader] = jsonValue, urlValue, headerValue
	t, err := template.New("http").Option("missingkey=error").Funcs(funcs).Parse(text)
	if err != nil {
		return nil, err
	}
	if len(t.Templates()) > 1 {
		return nil, errors.New("template definitions are not supported")
	}
	if t.Tree == nil {
		return t, nil
	}
	if err := ValidateValueTemplate(t.Tree.Root, escapeJSON); err != nil { //nolint:staticcheck
		return nil, err
	}
	escapeActions(t.Tree.Root, escape) //nolint:staticcheck
	return t, nil
}

// escapeActions ends every printed action with the escaper, as
// html/template does. Values already written as JSON are left as they are.
func escapeActions(n parse.Node, escape string) {
	switch n := n.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, child := range n.Nodes {
			escapeActions(child, escape)
		}
	case *parse.IfNode:
		escapeActions(n.List, escape)
		escapeActions(n.ElseList, escape)
	case *parse.WithNode:
		escapeActions(n.List, escape)
		escapeActions(n.ElseList, escape)
	case *parse.ActionNode:
		if len(n.Pipe.Decl) > 0 {
			return
		}
		last := n.Pipe.Cmds[len(n.Pipe.Cmds)-1]
		if id, ok := last.Args[0].(*parse.IdentifierNode); ok && escape == escapeJSON && slices.Contains([]string{"json", "toJson", "toRawJson"}, id.Ident) {
			return
		}
		n.Pipe.Cmds = append(n.Pipe.Cmds, &parse.CommandNode{NodeType: parse.NodeCommand, Args: []parse.Node{parse.NewIdentifier(escape)}})
	}
}

func (t *httpTemplates) render(ctx context.Context, method string, values map[string]any, bodyLimit int) (HTTPRequest, error) {
	req := HTTPRequest{Method: method}
	run := func(what string, t *template.Template, limit int) ([]byte, error) {
		b := &boundedBuffer{limit: limit, ctx: ctx, what: what}
		if err := t.Execute(b, values); err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		return b.Bytes(), nil
	}
	path, err := run("path", t.path, maxHTTPPath)
	if err != nil {
		return req, err
	}
	req.Path = string(path)
	if len(t.headers) > 0 {
		req.Headers = make(map[string]string, len(t.headers))
	}
	for name, h := range t.headers {
		value, err := run("header "+name, h, maxHTTPPath)
		if err != nil {
			return req, err
		}
		req.Headers[name] = string(value)
	}
	if t.body == nil {
		return req, nil
	}
	body, err := run("body", t.body, max(0, bodyLimit))
	if err != nil {
		return req, err
	}
	if !json.Valid(body) {
		return req, errors.New("the body is not valid JSON; printed values are written as JSON already, so leave out quotes around {{ … }}")
	}
	req.Body, req.ContentType = bytes.TrimSpace(body), "application/json"
	return req, nil
}
