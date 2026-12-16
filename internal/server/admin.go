package server

import (
	"net/http"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// poolDefaults tells the connection form what an empty pool field means.
func (s *Server) poolDefaults(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.engine.Limits(&store.Connection{}))
}

func (s *Server) drivers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"drivers":       engine.Drivers(),
		"files_enabled": engine.FilesEnabled(),
		"odbc_dialects": engine.OdbcDialects(),
	})
}

// ////////////////////////////////////////////
// logs

func (s *Server) adminLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	f := store.QueryLogFilter{
		UserID:       q.Get("user_id"),
		ConnectionID: q.Get("connection_id"),
		Search:       q.Get("search"),
		Source:       q.Get("source"),
		Status:       q.Get("status"),
		Before:       parseInt64(q.Get("before")),
		BeforeID:     q.Get("before_id"),
		From:         parseInt64(q.Get("from")),
		To:           parseInt64(q.Get("to")),
		Limit:        int(parseInt64(q.Get("limit"))),
		Offset:       int(max(0, parseInt64(q.Get("offset")))),
	}

	list, err := s.store.ListQueryLog(r.Context(), f)
	if err != nil {
		writeStoreError(w, err)

		return
	}

	total, err := s.store.CountQueryLog(r.Context(), f)
	if err != nil {
		writeStoreError(w, err)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"items": list, "total": total})
}

func (s *Server) adminGetSessionLifetime(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.auth.Lifetime())
}

func (s *Server) adminSetSessionLifetime(w http.ResponseWriter, r *http.Request) {
	var in auth.SessionLifetime
	if !readJSON(w, r, &in) {
		return
	}

	if err := in.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())

		return
	}

	if err := s.auth.SaveLifetime(r.Context(), in); err != nil {
		writeStoreError(w, err)

		return
	}

	writeJSON(w, http.StatusOK, s.auth.Lifetime())
}
