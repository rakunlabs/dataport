package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// The document workspace: collections and documents of a document database
// connection such as MongoDB, under the same grants as the SQL ones. Reads
// and writes go to the query log, written as a short description of the
// call.

var errNotDocument = errors.New("this connection is not a document database")

// documentStore opens the client of a document connection, through its
// proxy.
func (s *Server) documentStore(g *store.Grant, password string) (datastore.DocumentStore, error) {
	if engine.KindOf(g.Connection.DBType) != engine.KindDocument {
		return nil, errNotDocument
	}

	c, err := s.unsealed(g.Connection)
	if err != nil {
		return nil, err
	}

	return datastore.OpenDocument(c, password)
}

// documentGrant is grant for the document routes: the user's grant on a
// document connection with its client, closed when the request ends.
func (s *Server) documentGrant(w http.ResponseWriter, r *http.Request) (*store.Grant, datastore.DocumentStore) {
	g, password := s.grant(w, r)
	if g == nil {
		return nil, nil
	}

	d, err := s.documentStore(g, password)
	if err != nil {
		writeEngineError(w, r, err)

		return nil, nil
	}

	context.AfterFunc(r.Context(), d.Close)

	return g, d
}

func docRefParam(r *http.Request) datastore.DocRef {
	q := r.URL.Query()

	return datastore.DocRef{Database: q.Get("database"), Collection: q.Get("collection")}
}

// ////////////////////////////////////////////
// handlers

func (s *Server) documentCollections(w http.ResponseWriter, r *http.Request) {
	g, d := s.documentGrant(w, r)
	if g == nil {
		return
	}

	ctx, cancel := s.externalContext(r.Context(), g.Connection)
	defer cancel()

	list, err := d.Collections(ctx)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, list)
}

func (s *Server) documentCollection(w http.ResponseWriter, r *http.Request) {
	g, d := s.documentGrant(w, r)
	if g == nil {
		return
	}

	c, err := s.describeCollection(r.Context(), g, d, docRefParam(r))
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, c)
}

func (s *Server) documentFind(w http.ResponseWriter, r *http.Request) {
	var req datastore.FindRequest
	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil {
		return
	}

	res, err := s.findDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) documentCount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Filter json.RawMessage `json:"filter"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil {
		return
	}

	n, err := s.countDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req.Filter, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]int64{"count": n})
}

func (s *Server) documentAggregate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Pipeline json.RawMessage `json:"pipeline"`
		Limit    int             `json:"limit"`
		Confirm  bool            `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	writes, err := datastore.CheckPipeline(req.Pipeline)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	g, d := s.documentGrant(w, r)
	risk := engine.RiskWrite
	if datastore.ReplacesCollection(req.Pipeline) {
		risk = engine.RiskDDL
	}

	if g == nil || (writes && !writable(w, g, req.Confirm, risk)) {
		return
	}

	docs, err := s.aggregateDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req.Pipeline, req.Limit, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"documents": docs})
}

func (s *Server) documentInsert(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Documents []json.RawMessage `json:"documents"`
		Confirm   bool              `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	res, err := s.insertDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req.Documents, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) documentUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		datastore.UpdateRequest

		Confirm bool `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	res, err := s.updateDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req.UpdateRequest, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) documentDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Filter  json.RawMessage `json:"filter"`
		Many    bool            `json:"many"`
		Confirm bool            `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	res, err := s.deleteDocuments(r.Context(), currentUser(r), g, d, docRefParam(r), req.Filter, req.Many, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) documentStatement(w http.ResponseWriter, r *http.Request) {
	var req struct {
		datastore.StatementRequest

		Confirm bool `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, d := s.documentGrant(w, r)
	if g == nil {
		return
	}

	st, ok := d.(datastore.StatementStore)
	if !ok {
		writeEngineError(w, r, datastore.ErrNoStatements)

		return
	}

	if st.StatementWrites(req.Statement) && !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	res, err := s.runStatement(r.Context(), currentUser(r), g, st, req.StatementRequest, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"documents": res.Documents, "next": res.Next, "write": st.StatementWrites(req.Statement)})
}

// ////////////////////////////////////////////
// operations, shared by the workspace and the agents' tools

func (s *Server) describeCollection(ctx context.Context, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef) (*datastore.DocCollection, error) {
	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	return d.Collection(ctx, ref)
}

func (s *Server) findDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	req datastore.FindRequest, source string,
) (*datastore.FindResult, error) {
	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	if err := datastore.CheckFind(&req); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := d.Find(ctx, ref, req)

	rows := int64(0)
	if res != nil {
		rows = int64(len(res.Documents))
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("find", ref.String(),
		map[string]any{"filter": req.Filter, "projection": req.Projection, "sort": req.Sort, "cursor": req.Cursor, "limit": req.Limit}), rows, start, err)

	return res, err
}

func (s *Server) countDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	filter json.RawMessage, source string,
) (int64, error) {
	if err := datastore.CheckRef(ref); err != nil {
		return 0, err
	}

	if err := datastore.CheckFind(&datastore.FindRequest{Filter: filter}); err != nil {
		return 0, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	n, err := d.Count(ctx, ref, filter)

	s.externalLog(ctx, user, g.Connection, source, describeCall("count", ref.String(), map[string]any{"filter": filter}), n, start, err)

	return n, err
}

// aggregateDocuments runs a pipeline; one that writes, with $out or $merge,
// needs a writable grant, which the caller has confirmed.
func (s *Server) aggregateDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	pipeline json.RawMessage, limit int, source string,
) ([]json.RawMessage, error) {
	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	writes, err := datastore.CheckPipeline(pipeline)
	if err != nil {
		return nil, err
	}

	if writes && g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	// A pipeline that writes ends in its $out or $merge stage.
	if writes {
		limit = 0
	} else {
		limit = clampDocLimit(limit)
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	docs, err := d.Aggregate(ctx, ref, pipeline, limit)

	s.externalLog(ctx, user, g.Connection, source, describeCall("aggregate", ref.String(), map[string]any{"pipeline": pipeline, "limit": limit}),
		int64(len(docs)), start, err)

	return docs, err
}

func clampDocLimit(n int) int {
	switch {
	case n <= 0:
		return 50
	case n > datastore.MaxLimit:
		return datastore.MaxLimit
	}

	return n
}

func (s *Server) insertDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	docs []json.RawMessage, source string,
) (*datastore.WriteResult, error) {
	if g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	if err := datastore.CheckDocuments(docs); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := d.Insert(ctx, ref, docs)

	args := map[string]any{"documents": len(docs)}
	if res != nil {
		args["ids"] = res.InsertedIDs
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("insert", ref.String(), args), int64(len(docs)), start, err)

	return res, err
}

func (s *Server) updateDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	req datastore.UpdateRequest, source string,
) (*datastore.WriteResult, error) {
	if g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	if err := datastore.CheckUpdate(&req); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := d.Update(ctx, ref, req)

	op, args := "update", map[string]any{"filter": req.Filter, "update": req.Update, "many": req.Many}
	if len(req.Replace) > 0 && string(req.Replace) != "null" {
		op, args = "replace", map[string]any{"filter": req.Filter}
	}

	rows := int64(0)
	if res != nil {
		rows = res.Modified
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall(op, ref.String(), args), rows, start, err)

	return res, err
}

func (s *Server) deleteDocuments(ctx context.Context, user *store.User, g *store.Grant, d datastore.DocumentStore, ref datastore.DocRef,
	filter json.RawMessage, many bool, source string,
) (*datastore.WriteResult, error) {
	if g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	if err := datastore.CheckRef(ref); err != nil {
		return nil, err
	}

	if err := datastore.CheckDocDelete(filter, many); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := d.Delete(ctx, ref, filter, many)

	rows := int64(0)
	if res != nil {
		rows = res.Deleted
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("delete", ref.String(), map[string]any{"filter": filter, "many": many}), rows, start, err)

	return res, err
}

// runStatement runs a statement in the database's query language; one that
// writes needs a writable grant, which the caller has confirmed.
func (s *Server) runStatement(ctx context.Context, user *store.User, g *store.Grant, st datastore.StatementStore,
	req datastore.StatementRequest, source string,
) (*datastore.FindResult, error) {
	if err := datastore.CheckStatement(&req); err != nil {
		return nil, err
	}

	if st.StatementWrites(req.Statement) && g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := st.Statement(ctx, req)

	rows := int64(0)
	if res != nil {
		rows = int64(len(res.Documents))
	}

	text := req.Statement

	const maxText = 4000
	if len(text) > maxText {
		text = text[:maxText] + "…"
	}

	s.externalLog(ctx, user, g.Connection, source, text, rows, start, err)

	return res, err
}
