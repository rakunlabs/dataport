package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/datastore"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// The key-value workspace: keys and values of a key-value database
// connection such as Redis, under the same grants as the SQL ones. Reads
// and writes go to the query log; commands are written as they were typed.

var errNotKeyValue = errors.New("this connection is not a key-value database")

// keyValueStore opens the client of a key-value connection, through its
// proxy.
func (s *Server) keyValueStore(g *store.Grant, password string) (datastore.KeyValueStore, error) {
	if engine.KindOf(g.Connection.DBType) != engine.KindKeyValue {
		return nil, errNotKeyValue
	}

	c, err := s.unsealed(g.Connection)
	if err != nil {
		return nil, err
	}

	return datastore.OpenKeyValue(c, password)
}

func (s *Server) keyValueGrant(w http.ResponseWriter, r *http.Request) (*store.Grant, datastore.KeyValueStore, int) {
	g, password := s.grant(w, r)
	if g == nil {
		return nil, nil, 0
	}

	db, err := kvDB(g.Connection, r.URL.Query().Get("db"))
	if err != nil {
		writeEngineError(w, r, err)

		return nil, nil, 0
	}

	k, err := s.keyValueStore(g, password)
	if err != nil {
		writeEngineError(w, r, err)

		return nil, nil, 0
	}

	return g, k, db
}

// kvDB is the database number asked for, or the connection's own.
func kvDB(c *store.Connection, text string) (int, error) {
	if text == "" {
		text = strings.TrimSpace(c.Database)
	}

	if text == "" {
		return 0, nil
	}

	n, err := strconv.Atoi(text)
	if err != nil || n < 0 || n > 1<<16 {
		return 0, fmt.Errorf("%w: the database is a number", datastore.ErrBadRequest)
	}

	return n, nil
}

func kvRef(db int, key string) string {
	return "db" + strconv.Itoa(db) + " " + key
}

// ////////////////////////////////////////////
// handlers

func (s *Server) kvDatabases(w http.ResponseWriter, r *http.Request) {
	g, k, _ := s.keyValueGrant(w, r)
	if g == nil {
		return
	}

	ctx, cancel := s.externalContext(r.Context(), g.Connection)
	defer cancel()

	list, err := k.Databases(ctx)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, list)
}

func (s *Server) kvScan(w http.ResponseWriter, r *http.Request) {
	var req datastore.ScanKeys
	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil {
		return
	}

	res, err := s.scanKeys(r.Context(), currentUser(r), g, k, db, req, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) kvGet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil {
		return
	}

	v, err := s.getKey(r.Context(), currentUser(r), g, k, db, req.Key, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, v)
}

func (s *Server) kvSet(w http.ResponseWriter, r *http.Request) {
	var req struct {
		datastore.KVWrite

		Confirm bool `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	if err := s.setKey(r.Context(), currentUser(r), g, k, db, req.KVWrite, "web"); err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) kvExpire(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key     string `json:"key"`
		TTL     int64  `json:"ttl"`
		Confirm bool   `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	ok, err := s.expireKey(r.Context(), currentUser(r), g, k, db, req.Key, req.TTL, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]bool{"ok": ok})
}

func (s *Server) kvDelete(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Keys    []string `json:"keys"`
		Confirm bool     `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil || !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	n, err := s.deleteKeys(r.Context(), currentUser(r), g, k, db, req.Keys, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]int64{"deleted": n})
}

func (s *Server) kvCommand(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Command string `json:"command"`
		Confirm bool   `json:"confirm"`
	}

	if !readJSON(w, r, &req) {
		return
	}

	g, k, db := s.keyValueGrant(w, r)
	if g == nil {
		return
	}

	args, class, err := s.classifyCommand(r.Context(), g, k, req.Command)
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	if class == datastore.CommandWrite && !writable(w, g, req.Confirm, engine.RiskWrite) {
		return
	}

	reply, err := s.runCommand(r.Context(), currentUser(r), g, k, db, args, class, req.Command, "web")
	if err != nil {
		writeEngineError(w, r, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"reply": reply, "write": class == datastore.CommandWrite})
}

// ////////////////////////////////////////////
// operations, shared by the workspace and the agents' tools

func (s *Server) scanKeys(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	req datastore.ScanKeys, source string,
) (*datastore.ScanKeysResult, error) {
	if err := datastore.CheckScan(&req); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	res, err := k.Scan(ctx, db, req)

	rows := int64(0)
	if res != nil {
		rows = int64(len(res.Keys))
	}

	s.externalLog(ctx, user, g.Connection, source, describeCall("scan", "db"+strconv.Itoa(db),
		map[string]any{"pattern": req.Pattern, "type": req.Type, "cursor": req.Cursor, "limit": req.Limit}), rows, start, err)

	return res, err
}

func (s *Server) getKey(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	key, source string,
) (*datastore.KVValue, error) {
	if err := datastore.CheckKey(key); err != nil {
		return nil, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	v, err := k.Get(ctx, db, key)

	s.externalLog(ctx, user, g.Connection, source, describeCall("get", kvRef(db, key), nil), 1, start, err)

	return v, err
}

func (s *Server) setKey(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	w datastore.KVWrite, source string,
) error {
	if g.ReadOnly {
		return engine.ErrReadOnly
	}

	if err := datastore.CheckWrite(&w); err != nil {
		return err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	err := k.Set(ctx, db, w)

	s.externalLog(ctx, user, g.Connection, source, describeCall("set", kvRef(db, w.Key), map[string]any{"type": w.Type, "ttl": w.TTL}), 1, start, err)

	return err
}

func (s *Server) expireKey(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	key string, ttl int64, source string,
) (bool, error) {
	if g.ReadOnly {
		return false, engine.ErrReadOnly
	}

	if err := datastore.CheckKey(key); err != nil {
		return false, err
	}

	if err := datastore.CheckTTL(ttl); err != nil {
		return false, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	ok, err := k.Expire(ctx, db, key, ttl)

	s.externalLog(ctx, user, g.Connection, source, describeCall("expire", kvRef(db, key), map[string]any{"ttl": ttl}), 1, start, err)

	return ok, err
}

func (s *Server) deleteKeys(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	keys []string, source string,
) (int64, error) {
	if g.ReadOnly {
		return 0, engine.ErrReadOnly
	}

	if err := datastore.CheckKeys(keys); err != nil {
		return 0, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	n, err := k.Delete(ctx, db, keys)

	s.externalLog(ctx, user, g.Connection, source, describeCall("delete", "db"+strconv.Itoa(db), map[string]any{"keys": keys}), n, start, err)

	return n, err
}

// classifyCommand parses a command line and tells whether it writes.
func (s *Server) classifyCommand(ctx context.Context, g *store.Grant, k datastore.KeyValueStore, line string) ([]string, datastore.CommandClass, error) {
	if len(line) > 1<<20 {
		return nil, 0, fmt.Errorf("%w: the command is too long", datastore.ErrBadRequest)
	}

	args, err := datastore.ParseCommand(line)
	if err != nil {
		return nil, 0, err
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	class, err := k.Classify(ctx, args)

	return args, class, err
}

// runCommand runs a classified command; one that writes needs a writable
// grant, which the caller has confirmed.
func (s *Server) runCommand(ctx context.Context, user *store.User, g *store.Grant, k datastore.KeyValueStore, db int,
	args []string, class datastore.CommandClass, line, source string,
) (any, error) {
	if class == datastore.CommandWrite && g.ReadOnly {
		return nil, engine.ErrReadOnly
	}

	ctx, cancel := s.externalContext(ctx, g.Connection)
	defer cancel()

	start := time.Now()
	reply, err := k.Do(ctx, db, args)

	rows := int64(1)
	if l, ok := reply.([]any); ok {
		rows = int64(len(l))
	}

	text := "db" + strconv.Itoa(db) + " " + line

	const maxText = 4000
	if len(text) > maxText {
		text = text[:maxText] + "…"
	}

	s.externalLog(ctx, user, g.Connection, source, text, rows, start, err)

	return reply, err
}
