package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// The vector workspace: collections and points of a vector database
// connection, under the same grants as the SQL ones. Reads and writes go to
// the query log, written as a short description of the call.

var errNotVector = errors.New("this connection is not a vector database")

// vectorStore opens the client of a vector connection, through its proxy.
func (s *Server) vectorStore(g *store.Grant, password string) (datastore.VectorStore, error) {
	if engine.KindOf(g.Connection.DBType) != engine.KindVector {
		return nil, errNotVector
	}

	c, err := s.unsealed(g.Connection)
	if err != nil {
		return nil, err
	}

	return datastore.OpenVector(c, password)
}

// unsealed is c with its proxy decrypted, for the clients of the databases
// served outside the engine.
func (s *Server) unsealed(c *store.Connection) (*store.Connection, error) {
	if c.ProxyEnc == "" || c.ProxyURL != "" {
		return c, nil
	}

	raw, err := s.cipher.Decrypt(c.ProxyEnc)
	if err != nil {
		return nil, errors.New("the connection's proxy cannot be read; enter it again in the connection settings")
	}

	cc := *c
	cc.ProxyURL = raw

	return &cc, nil
}

// vectorGrant is grant for the vector routes: the user's grant on a vector
// connection with its client.
func (s *Server) vectorGrant(w http.ResponseWriter, r *http.Request) (*store.Grant, datastore.VectorStore) {
	g, password := s.grant(w, r)
	if g == nil {
		return nil, nil
	}

	v, err := s.vectorStore(g, password)
	if err != nil {
		writeEngineError(w, r, err)

		return nil, nil
	}

	return g, v
}

// externalContext bounds a call to a database served outside the engine by
// the connection's timeout.
func (s *Server) externalContext(ctx context.Context, c *store.Connection) (context.Context, context.CancelFunc) {
	if d := s.timeout(c); d > 0 {
		return context.WithTimeout(ctx, d)
	}

	return context.WithCancel(ctx)
}

// externalLog records a call to a database served outside the engine in
// the query log.
func (s *Server) externalLog(ctx context.Context, user *store.User, c *store.Connection, source, text string, rows int64, start time.Time, err error) {
	entry := logEntry(user, c, text, source)
	entry.RowCount, entry.DurationMS = rows, time.Since(start).Milliseconds()

	if err != nil {
		failed(entry, "error", err)
	}

	s.audit(ctx, entry)
}

// describeCall writes a call for the query log, with its arguments
// as JSON, cut short when long.
func describeCall(op, collection string, args any) string {
	text := op + " " + collection

	if args != nil {
		if b, err := json.Marshal(args); err == nil && string(b) != "{}" {
			text += " " + string(b)
		}
	}

	const maxText = 4000
	if len(text) > maxText {
		text = text[:maxText] + "…"
	}

	return text
}

// ////////////////////////////////////////////
// handlers

func (s *Server) vectorCollections(w http.ResponseWriter, r *http.Request) {
	g, v := s.vectorGrant(w, r)
	if g == nil {
		return
	}

	ctx, cancel := s.externalContext(r.Context(), g.Connection)
	defer cancel()

	list, err := v.Collections(ctx)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, list)
}

func (s *Server) vectorCollection(w http.ResponseWriter, r *http.Request) {
	g, v := s.vectorGrant(w, r)
	if g == nil {
		return
	}

	if err := checkCollection(collectionParam(r)); err != nil {
		writeEngineError(w, r, err)

		return
	}

	ctx, cancel := s.externalContext(r.Context(), g.Connection)
	defer cancel()

	c, err := v.Collection(ctx, collectionParam(r))
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, c)
}

func (s *Server) vectorScroll(w http.ResponseWriter, r *http.Request) {
	var req datastore.ScrollRequest
	if !readJSON(w, r, &req) {
		return
	}

	g, v := s.vectorGrant(w, r)
	if g == nil {
		return
	}

	res, err := s.scrollPoints(r.Context(), currentUser(r), g, v, collectionParam(r), req, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) vectorSearch(w http.ResponseWriter, r *http.Request) {
	var req datastore.SearchRequest
	if !readJSON(w, r, &req) {
		return
	}

	g, v := s.vectorGrant(w, r)
	if g == nil {
		return
	}

	points, err := s.searchPoints(r.Context(), currentUser(r), g, v, collectionParam(r), req, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"points": points})
}

func (s *Server) vectorCount(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Filter json.RawMessage `json:"filter"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, v := s.vectorGrant(w, r)
	if g == nil {
		return
	}

	if err := checkCollection(collectionParam(r)); err != nil {
		writeEngineError(w, r, err)

		return
	}

	if err := datastore.CheckFilter(req.Filter); err != nil {
		writeEngineError(w, r, err)

		return
	}

	ctx, cancel := s.externalContext(r.Context(), g.Connection)
	defer cancel()

	n, err := v.Count(ctx, collectionParam(r), req.Filter)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]int64{"count": n})
}

func (s *Server) vectorUpsert(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Points  []datastore.Point `json:"points"`
		Confirm bool              `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, v := s.vectorGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	n, err := s.upsertPoints(r.Context(), currentUser(r), g, v, collectionParam(r), req.Points, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]int{"written": n})
}

func (s *Server) vectorDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs     []any           `json:"ids"`
		Filter  json.RawMessage `json:"filter"`
		Confirm bool            `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, v := s.vectorGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	if err := s.deletePoints(r.Context(), currentUser(r), g, v, collectionParam(r), req.IDs, req.Filter, "web"); err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// ////////////////////////////////////////////
// operations, shared by the workspace and the agents' tools

func collectionParam(r *http.Request) string {
	return r.URL.Query().Get("collection")
}

func checkCollection(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 255 {
		return fmt.Errorf("%w: collection name is required", datastore.ErrBadRequest)
	}

	return nil
}

func (s *Server) scrollPoints(ctx context.Context, user *store.User, g *store.Grant, v datastore.VectorStore, collection string,
	req datastore.ScrollRequest, source string,
) (*datastore.ScrollResult, error) {
	if err := checkCollection(collection); err != nil {
		return nil, err
	}

	if err := datastore.CheckScroll(&req); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := v.Scroll(ctx, collection, req)

	rows := int64(0)
	if res != nil {
		rows = int64(len(res.Points))
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("scroll", collection, map[string]any{"filter": req.Filter, "limit": req.Limit}), rows, start, err)

	return res, err
}

func (s *Server) searchPoints(ctx context.Context, user *store.User, g *store.Grant, v datastore.VectorStore, collection string,
	req datastore.SearchRequest, source string,
) ([]datastore.Point, error) {
	if err := checkCollection(collection); err != nil {
		return nil, err
	}

	if err := datastore.CheckSearch(&req); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	points, err := v.Search(ctx, collection, req)

	// The query vector itself would fill the log; its size says enough.
	args := map[string]any{"limit": req.Limit, "filter": req.Filter, "using": req.Using}
	if req.ID != nil {
		args["id"] = req.ID
	} else {
		args["vector_size"] = len(req.Vector)
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("search", collection, args), int64(len(points)), start, err)

	return points, err
}

func (s *Server) upsertPoints(ctx context.Context, user *store.User, g *store.Grant, v datastore.VectorStore, collection string,
	points []datastore.Point, source string,
) (int, error) {
	if g.ReadOnly {
		return 0, engine.ErrReadOnly
	}

	if err := checkCollection(collection); err != nil {
		return 0, err
	}

	if err := datastore.CheckPoints(points); err != nil {
		return 0, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	ids := make([]any, len(points))
	for i, p := range points {
		ids[i] = p.ID
	}

	start := time.Now()
	err := v.Upsert(ctx, collection, points)

	s.externalLog(ctx, user, g.Connection, source, describeCall("upsert", collection, map[string]any{"ids": ids}), int64(len(points)), start, err)

	if err != nil {
		return 0, err
	}

	return len(points), nil
}

func (s *Server) deletePoints(ctx context.Context, user *store.User, g *store.Grant, v datastore.VectorStore, collection string,
	ids []any, filter json.RawMessage, source string,
) error {
	if g.ReadOnly {
		return engine.ErrReadOnly
	}

	if err := checkCollection(collection); err != nil {
		return err
	}

	if err := datastore.CheckDelete(ids, filter); err != nil {
		return err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	err := v.Delete(ctx, collection, ids, filter)

	s.externalLog(ctx, user, g.Connection, source, describeCall("delete", collection, map[string]any{"ids": ids, "filter": filter}), int64(len(ids)), start, err)

	return err
}
