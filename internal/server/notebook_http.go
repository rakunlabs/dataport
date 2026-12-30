package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

const (
	// maxHTTPBatches is how many requests the run history lists.
	maxHTTPBatches = 200
	// An answer to a sink is kept up to maxSinkAnswer in the result, unless
	// the sink names the fields to keep, and up to maxHTTPError in an error message.
	maxSinkAnswer = 64 << 10
	maxHTTPError  = 4 << 10
	// A preview shows the first requests, each cut to a readable length.
	previewRequests = 3
	previewBody     = 2000
)

// httpSummary is what the run history keeps of an HTTP cell: no paths and
// no bodies.
type httpSummary struct {
	Requests int `json:"requests"`
	Failed   int `json:"failed"`
	// Rows counts the rows of accepted requests.
	Rows int64 `json:"rows"`
	// Batches lists the first requests.
	Batches []httpBatch `json:"batches,omitempty"`
}

type httpBatch struct {
	// Status is 0 when no answer came.
	Status     int   `json:"status"`
	Rows       int   `json:"rows"`
	DurationMS int64 `json:"duration_ms"`
}

func (h *httpSummary) add(b httpBatch, ok bool) {
	h.Requests++
	if ok {
		h.Rows += int64(b.Rows)
	} else {
		h.Failed++
	}
	if len(h.Batches) < maxHTTPBatches {
		h.Batches = append(h.Batches, b)
	}
}

// wholeCells lists the cells whose rows are sent, compared, counted or read
// by a program: they are read
// up to the server's row limit, and a cut result is refused.
func wholeCells(plan []notebook.Cell) map[string]bool {
	out := map[string]bool{}
	for _, c := range plan {
		if c.Sink != nil && c.Sink.From != "" {
			out[c.Sink.From] = true
		}
		if c.Program != nil {
			for _, p := range c.Dependencies {
				out[p] = true
			}
		}
		if c.Compare != nil {
			out[c.Compare.Left], out[c.Compare.Right] = true, true
		}
		if c.Check != nil {
			out[c.Check.From] = true
		}
	}
	return out
}

func needWhole(partial map[string]bool, paths ...string) error {
	for _, p := range paths {
		if partial[p] {
			return fmt.Errorf("cell %s returned only part of its rows; raise its row limit", p)
		}
	}
	return nil
}

func cellRows(values map[string]any, path string) []map[string]any {
	rows, _ := values[path].([]map[string]any)
	return rows
}

// lastRows gives the last row result by column name, and whether it was cut.
func lastRows(result *engine.ExecResult) ([]map[string]any, bool) {
	rows, truncated := []map[string]any{}, false
	for _, rs := range result.Results {
		if rs.Kind != "rows" {
			continue
		}
		rows, truncated = make([]map[string]any, 0, len(rs.Rows)), rs.Truncated
		for _, row := range rs.Rows {
			m := map[string]any{}
			for i, col := range rs.Columns {
				if i < len(row) {
					m[col.Name] = row[i]
				}
			}
			rows = append(rows, m)
		}
	}
	return rows, truncated
}

// rowsResult shows rows as a query result, without the first skip ones.
func rowsResult(statement string, rows []map[string]any, skip int) *engine.ExecResult {
	names := map[string]bool{}
	for _, row := range rows {
		for k := range row {
			names[k] = true
		}
	}
	rs := &engine.ResultSet{Kind: "rows", Statement: statement, Rows: [][]any{}}
	keys := slices.Sorted(maps.Keys(names))
	for _, k := range keys {
		rs.Columns = append(rs.Columns, engine.Column{Name: k})
	}
	for _, row := range rows[min(max(0, skip), len(rows)):] {
		values := make([]any, len(keys))
		for i, k := range keys {
			values[i] = row[k]
		}
		rs.Rows = append(rs.Rows, values)
	}
	return &engine.ExecResult{Results: []*engine.ResultSet{rs}}
}

// openAPI opens the HTTP API of a grant through its proxy.
func (s *Server) openAPI(g *store.Grant, password string) (*datastore.API, error) {
	c, err := s.local.Unseal(g.Connection)
	if err != nil {
		return nil, err
	}
	return datastore.OpenAPI(c, password)
}

// callHTTP makes one request within the cell's time limit.
func (s *Server) callHTTP(ctx context.Context, api *datastore.API, c *store.Connection, cell notebook.Cell, req notebook.HTTPRequest, limit int64) (*datastore.APIResponse, httpBatch, error) {
	if d := s.runTimeout(c, cell.TimeoutSec); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}
	start := time.Now()
	res, err := api.Do(ctx, req.Method, req.Path, req.Headers, req.Body, req.ContentType, limit)
	b := httpBatch{Rows: req.Rows, DurationMS: time.Since(start).Milliseconds()}
	if res != nil {
		b.Status = res.Status
	}
	return res, b, err
}

// answerError is a refusal with the API's own message.
func answerError(req notebook.HTTPRequest, res *datastore.APIResponse) error {
	body := strings.ToValidUTF8(strings.TrimSpace(string(res.Body)), "")
	if len(body) > maxHTTPError {
		body = strings.ToValidUTF8(body[:maxHTTPError], "") + "…"
	}
	if body == "" {
		body = http.StatusText(res.Status)
	}
	return fmt.Errorf("%s %s answered %d: %s", req.Method, req.Path, res.Status, body)
}

// keptAnswer is what the result keeps of the answer to a sink: the fields
// at paths, in their place, or else the start of the text. The API has taken
// the rows by then, so an answer without the fields is no error.
func keptAnswer(res *datastore.APIResponse, paths []string) string {
	if len(paths) > 0 && res.OK() && !res.Truncated {
		if answer, err := decodeAnswer(res.Body); err == nil {
			if b, err := json.Marshal(pick(answer, paths)); err == nil {
				return string(b)
			}
		}
	}
	body, cut := res.Body, res.Truncated
	if len(body) > maxSinkAnswer {
		body, cut = body[:maxSinkAnswer], true
	}
	text := strings.ToValidUTF8(string(body), "")
	if cut {
		text += "…"
	}
	return text
}

// pick copies the values at dotted paths, leaving out those that are not
// there.
func pick(answer any, paths []string) map[string]any {
	out := map[string]any{}
	// The shortest first: a path below one already copied adds nothing.
	paths = slices.Clone(paths)
	slices.SortStableFunc(paths, func(a, b string) int { return strings.Count(a, ".") - strings.Count(b, ".") })
next:
	for _, path := range paths {
		v, ok := at(answer, path)
		if !ok {
			continue
		}
		parts := strings.Split(path, ".")
		for i := range parts {
			if slices.Contains(paths, strings.Join(parts[:i], ".")) {
				continue next
			}
		}
		m := out
		for _, part := range parts[:len(parts)-1] {
			child, ok := m[part].(map[string]any)
			if !ok {
				child = map[string]any{}
				m[part] = child
			}
			m = child
		}
		m[parts[len(parts)-1]] = v
	}
	return out
}

// maxHTTPPages bounds the pages one source cell reads.
const maxHTTPPages = 1000

// readHTTP runs an HTTP source cell. It returns every page or an error,
// never a part of the list.
func (s *Server) readHTTP(ctx context.Context, user *store.User, cell notebook.Cell, access cellGrants, vars notebook.HTTPVars, source string, cr *notebookCellResult) (rows []map[string]any, err error) {
	c := access.src.Connection
	api, err := s.openAPI(access.src, access.srcPassword)
	if err != nil {
		return nil, err
	}
	defer api.Close()
	req, err := cell.Request.Render(ctx, vars)
	if err != nil {
		return nil, err
	}
	csvFile := cell.Request.Format == notebook.FormatCSV
	if csvFile && req.Headers["Accept"] == "" {
		if req.Headers == nil {
			req.Headers = map[string]string{}
		}
		req.Headers["Accept"] = "text/csv"
	}
	pages := pager{Paging: cell.Request.Paging, seen: map[string]bool{}}
	req.Path = pages.first(req.Path)
	if err := api.Check(req.Method, req.Path, req.Headers); err != nil {
		return nil, err
	}

	cr.HTTP = &httpSummary{}
	start, budget := time.Now(), int64(s.notebookCfg().MaxOutputBytes)
	defer func() {
		s.log(ctx, user, c, fmt.Sprintf("-- HTTP GET %s, %d requests", cell.Request.Path, cr.HTTP.Requests), err, int64(len(rows)), time.Since(start).Milliseconds(), source)
	}()
	page := func() ([]map[string]any, any, *datastore.APIResponse, error) {
		res, b, err := s.callHTTP(ctx, api, c, cell, req, budget)
		var list []map[string]any
		var answer any
		switch {
		case err != nil:
		case !res.OK():
			err = answerError(req, res)
		case res.Truncated:
			err = errors.New("the answer is incomplete or larger than the notebook's result budget")
		case csvFile:
			list, err = notebook.DecodeCSV(string(res.Body), ',')
		default:
			budget -= int64(len(res.Body))
			if answer, err = decodeAnswer(res.Body); err == nil {
				list, err = answerRows(answer, cell.Request.Rows, pages.Paging != nil)
			}
		}
		b.Rows = len(list)
		cr.HTTP.add(b, err == nil)
		return list, answer, res, err
	}
	rows = []map[string]any{}
	for {
		list, answer, res, err := page()
		if err != nil {
			if cr.HTTP.Requests > 1 {
				err = fmt.Errorf("page %d: %w", cr.HTTP.Requests, err)
			}
			return nil, err
		}
		rows = append(rows, list...)
		next, err := pages.next(api, req.Path, answer, res, len(list), len(rows))
		if err != nil {
			return nil, err
		}
		if next == "" {
			if err := checkTotal(answer, cell.Request.Total, len(rows)); err != nil {
				return nil, err
			}
			return fillRows(rows), nil
		}
		if cr.HTTP.Requests == maxHTTPPages {
			return nil, fmt.Errorf("the list has more than %d pages; ask for larger pages", maxHTTPPages)
		}
		req.Path = next
	}
}

// pager finds the request of the next page.
type pager struct {
	*notebook.Paging
	// seen holds the paths asked for, to notice pages that go in circles.
	seen map[string]bool
	// last is the page before, to notice an API that ignores the parameter.
	last string
}

func (p *pager) first(path string) string {
	if p.Paging != nil && (p.Type == notebook.PageNumber || p.Type == notebook.PageOffset) {
		path = withParam(path, p.Param, strconv.Itoa(p.Start))
	}
	p.seen[path] = true
	return path
}

// next gives the path of the page after the one just read, or "" when that
// was the last. got is how many rows it had, total how many came so far.
func (p *pager) next(api *datastore.API, path string, answer any, res *datastore.APIResponse, got, total int) (string, error) {
	if p.Paging == nil {
		return "", nil
	}
	next := ""
	switch p.Type {
	case notebook.PageLink:
		if next = res.NextLink(); next == "" {
			return "", nil
		}
	case notebook.PageNext, notebook.PageCursor:
		v, err := nextValue(answer, p.Path)
		if err != nil || v == "" {
			return "", err
		}
		next = v
	default:
		if got == 0 {
			return "", nil
		}
		body := string(res.Body)
		if body == p.last {
			return "", fmt.Errorf("two pages are the same; the API may not know the parameter %s", p.Param)
		}
		p.last = body
		n := p.Start + total
		if p.Type == notebook.PageNumber {
			n = p.Start + len(p.seen)
		}
		next = strconv.Itoa(n)
	}
	var err error
	if p.Type == notebook.PageLink || p.Type == notebook.PageNext {
		next, err = api.Follow(path, next)
	} else {
		next = withParam(path, p.Param, next)
	}
	if err != nil {
		return "", err
	}
	if p.seen[next] {
		return "", errors.New("the API gave a page again that was already read")
	}
	p.seen[next] = true
	return next, nil
}

// withParam sets one query parameter of a path, leaving the rest as it is.
func withParam(path, name, value string) string {
	raw, query, _ := strings.Cut(path, "?")
	var kept []string
	for part := range strings.SplitSeq(query, "&") {
		key, _, _ := strings.Cut(part, "=")
		if k, err := url.QueryUnescape(key); part != "" && (err != nil || k != name) {
			kept = append(kept, part)
		}
	}
	return raw + "?" + strings.Join(append(kept, url.QueryEscape(name)+"="+url.QueryEscape(value)), "&")
}

// nextValue reads a cursor or address. A last page may have it null, empty
// or leave it out, but not the object it belongs in.
func nextValue(answer any, path string) (string, error) {
	parent, name := "", path
	if i := strings.LastIndex(path, "."); i >= 0 {
		parent, name = path[:i], path[i+1:]
	}
	v, ok := at(answer, parent)
	m, object := v.(map[string]any)
	if !ok || !object {
		return "", fmt.Errorf("the answer has no place for %s", path)
	}
	switch x := m[name].(type) {
	case nil:
		return "", nil
	case string:
		return x, nil
	case json.Number:
		return x.String(), nil
	case bool:
		if !x {
			return "", nil
		}
	}
	return "", fmt.Errorf("%s in the answer is not a cursor or an address", path)
}

func checkTotal(answer any, path string, rows int) error {
	if path == "" {
		return nil
	}
	v, _ := at(answer, path)
	n, err := strconv.Atoi(fmt.Sprint(v))
	if err != nil {
		return fmt.Errorf("the answer has no number at %s", path)
	}
	if n != rows {
		return fmt.Errorf("the API reports %d rows but %d were read; the list may be paged or have changed meanwhile", n, rows)
	}
	return nil
}

func decodeAnswer(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, errors.New("the answer is not valid JSON")
	}
	return v, nil
}

// at walks a dotted path through objects.
func at(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	for part := range strings.SplitSeq(path, ".") {
		m, ok := v.(map[string]any)
		if ok {
			v, ok = m[part]
		}
		if !ok {
			return nil, false
		}
	}
	return v, true
}

// answerRows reads the list at path as rows. Objects are rows of their
// fields, any other item is a row with the column value. A null list is
// empty. A single object is one row, except where pages are read.
func answerRows(answer any, path string, paged bool) ([]map[string]any, error) {
	v, ok := at(answer, path)
	if !ok {
		return nil, fmt.Errorf("the answer has no %s", path)
	}
	list, ok := v.([]any)
	if !ok && (v != nil || path == "") {
		if _, object := v.(map[string]any); !object || paged {
			return nil, errors.New("the answer holds no list where the rows are read from")
		}
		list = []any{v}
	}
	rows := make([]map[string]any, len(list))
	for i, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			m = map[string]any{"value": item}
		}
		rows[i] = m
	}
	return rows, nil
}

// fillRows gives every row every column: a field some objects leave out
// reads as null.
func fillRows(rows []map[string]any) []map[string]any {
	names := map[string]bool{}
	for _, row := range rows {
		for k := range row {
			names[k] = true
		}
	}
	for _, row := range rows {
		for k := range names {
			if _, ok := row[k]; !ok {
				row[k] = nil
			}
		}
	}
	return rows
}

// sendHTTP runs an HTTP sink cell. Every request is rendered and checked
// before the first is sent. The result lists the requests made with the
// API's answers, also when one failed.
func (s *Server) sendHTTP(ctx context.Context, user *store.User, cell notebook.Cell, access cellGrants, rows []map[string]any, vars notebook.HTTPVars, req notebookRunRequest, p runPolicy, source string, cr *notebookCellResult) (*engine.ExecResult, error) {
	c := access.dst.Connection
	api, err := s.openAPI(access.dst, access.dstPassword)
	if err != nil {
		return nil, err
	}
	defer api.Close()
	requests, err := cell.Sink.Requests(ctx, rows, vars)
	if err != nil {
		return nil, err
	}
	for i, r := range requests {
		if err := api.Check(r.Method, r.Path, r.Headers); err != nil {
			return nil, fmt.Errorf("request %d: %w; nothing was sent", i+1, err)
		}
	}
	exact, err := json.Marshal(requests)
	if err != nil {
		return nil, err
	}
	cr.Confirmation = confirmationDigest(c.ID, string(exact), nil)
	cr.NeedsConfirmation = len(requests) > 0 && asksFirst(cell, access, p)
	if req.Preview {
		cr.Status, cr.SQL = "preview", shownRequests(c.Name, requests, len(rows))
		return nil, nil
	}
	if cr.NeedsConfirmation && req.Confirmations[cell.Path] != cr.Confirmation {
		cr.Status, cr.SQL = "confirmation_required", shownRequests(c.Name, requests, len(rows))
		return nil, errors.New("confirm the exact requests before sending them to this production API")
	}

	cr.HTTP = &httpSummary{}
	rs := &engine.ResultSet{Kind: "rows", Statement: "-- " + cell.Sink.Method + " " + cell.Sink.Path, Rows: [][]any{}, Columns: []engine.Column{
		{Name: "request"}, {Name: "path"}, {Name: "status"}, {Name: "rows"}, {Name: "duration_ms"}, {Name: "response"},
	}}
	kept, budget := 0, s.notebookCfg().MaxOutputBytes/2
	limit := int64(maxSinkAnswer)
	if len(cell.Sink.Answer) > 0 {
		limit = max(limit, int64(s.notebookCfg().MaxOutputBytes))
	}
	var first error
	start := time.Now()
	for i, r := range requests {
		res, b, err := s.callHTTP(ctx, api, c, cell, r, limit)
		answer := ""
		if err == nil {
			answer = keptAnswer(res, cell.Sink.Answer)
			if !res.OK() {
				err = answerError(r, res)
			}
		} else {
			err = fmt.Errorf("request %d got no answer, so the API may or may not have taken it: %s", i+1, notebookPublicError(user, err))
			answer = err.Error()
		}
		cr.HTTP.add(b, err == nil)
		// Long runs drop later answers rather than the whole result.
		if kept += len(answer); kept > budget {
			answer = ""
			rs.Truncated = true
		}
		rs.Rows = append(rs.Rows, []any{i + 1, r.Path, b.Status, b.Rows, b.DurationMS, answer})
		if err == nil {
			continue
		}
		if first == nil {
			first = err
		}
		if !cell.Sink.ContinueOnError || ctx.Err() != nil {
			break
		}
	}
	if first != nil && len(requests) > 1 {
		first = fmt.Errorf("%d of %d requests sent, %d failed: %w", cr.HTTP.Requests, len(requests), cr.HTTP.Failed, first)
	}
	ms := time.Since(start).Milliseconds()
	s.log(ctx, user, c, fmt.Sprintf("-- HTTP %s %s, %d requests", cell.Sink.Method, cell.Sink.Path, cr.HTTP.Requests), first, cr.HTTP.Rows, ms, source)
	return &engine.ExecResult{Results: []*engine.ResultSet{rs}, DurationMS: ms, Committed: cr.HTTP.Requests > cr.HTTP.Failed}, first
}

// shownRequests is what a preview and a confirmation show: the totals and
// the first requests.
func shownRequests(target string, requests []notebook.HTTPRequest, rows int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "-- HTTP target: %s; requests: %d, rows: %d", target, len(requests), rows)
	for i, r := range requests {
		if i == previewRequests {
			fmt.Fprintf(&b, "\n\n-- and %d more requests", len(requests)-i)
			break
		}
		fmt.Fprintf(&b, "\n\n%s %s", r.Method, r.Path)
		for _, k := range slices.Sorted(maps.Keys(r.Headers)) {
			fmt.Fprintf(&b, "\n%s: %s", k, r.Headers[k])
		}
		body := string(r.Body)
		if len(body) > previewBody {
			body = strings.ToValidUTF8(body[:previewBody], "") + fmt.Sprintf("… (%d bytes)", len(r.Body))
		}
		if body != "" {
			b.WriteString("\n\n" + body)
		}
	}
	return b.String()
}

// scheduledRunDone reports a scheduled run that did not complete, or any
// where the schedule asks for it. One a user stopped is no failure.
func (s *Server) scheduledRunDone(v *store.NotebookSchedule, doc notebook.Document, out notebookResult) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out.Status == "completed" {
		if err := s.store.SucceedNotebookSchedule(ctx, v.ID, time.Now().UnixMilli()); err != nil {
			slog.Warn("record a completed notebook schedule", "schedule", v.ID, "error", err)
		}
	}
	if ok, err := s.store.SettleNotebookScheduleRun(ctx, v.ID, out.ID); err == nil && !ok {
		return
	}
	if out.Status == "completed" && (!v.NotifyMail.Success || len(v.NotifyEmails) == 0) {
		return
	}
	if out.Status == "cancelled" {
		if run, err := s.store.GetNotebookRun(ctx, out.ID); err == nil && run.CancelRequested {
			return
		}
	}
	if out.Status != "completed" && s.tryAgain(ctx, v) {
		return
	}
	f := scheduleNotice(v, notebookRunMetadata(out))
	if in, err := doc.Inputs(v.Inputs); err == nil {
		f.inputs = in
	}
	s.notifyInBackground(f)
}

func (s *Server) notifyFailedStart(v *store.NotebookSchedule, err error) {
	msg := "the run did not start"
	var refused *runFailure
	if errors.As(err, &refused) {
		msg = refused.msg
	}
	// Another attempt changes nothing about a refusal, but the server may
	// have been busy or the store away.
	if refused == nil || refused.status >= http.StatusInternalServerError || refused.status == http.StatusTooManyRequests {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if s.tryAgain(ctx, v) {
			return
		}
	}
	s.notifyInBackground(scheduleNotice(v, notebookResult{Status: "not_started", Error: msg, Cells: []notebookCellResult{}}))
}

func (s *Server) notifyInBackground(f failureNotice) {
	send := func() {
		ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
		defer cancel()
		if err := s.notifyFailure(ctx, f); err != nil {
			slog.Error("notify about a notebook schedule", "schedule", f.Schedule.ID, "error", err)
		}
	}
	// During shutdown the caller's worker is still waited for.
	if !s.addWorker() {
		send()
		return
	}
	go func() {
		defer s.notebookWorkers.Done()
		send()
	}()
}
