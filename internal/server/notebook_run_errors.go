package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
)

// The run history everyone may see keeps no error texts, as those may hold
// data. They are kept sealed beside it for who ran the notebook and admins,
// or nobody could tell why a scheduled run failed.

const (
	maxRunErrors    = 20
	maxRunErrorText = 4 << 10
)

type runError struct {
	Cell  string `json:"cell"`
	Error string `json:"error"`
}

// keepRunErrors saves the errors of a finished run; the last ones when there
// are many, as the run ended with those.
func (s *Server) keepRunErrors(ctx context.Context, out notebookResult) {
	var list []runError
	for _, c := range out.Cells {
		if c.Error == "" {
			continue
		}
		msg := c.Error
		if len(msg) > maxRunErrorText {
			msg = strings.ToValidUTF8(msg[:maxRunErrorText], "") + "…"
		}
		list = append(list, runError{Cell: c.Path, Error: msg})
	}
	if len(list) == 0 && out.Error != "" {
		list = append(list, runError{Cell: "run", Error: out.Error})
	}
	if len(list) == 0 {
		return
	}
	raw, err := json.Marshal(list[max(0, len(list)-maxRunErrors):])
	if err == nil {
		var sealed string
		if sealed, err = s.cipher.Encrypt(string(raw)); err == nil {
			err = s.store.SetNotebookRunErrors(ctx, out.ID, sealed)
		}
	}
	if err != nil {
		slog.Error("save the errors of a notebook run", "run", out.ID, "error", err)
	}
}

// runErrors reads them; the caller has checked who asks.
func (s *Server) runErrors(ctx context.Context, id string) []runError {
	sealed, err := s.store.NotebookRunErrors(ctx, id)
	if err != nil || sealed == "" {
		return nil
	}
	var list []runError
	raw, err := s.cipher.Decrypt(sealed)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &list)
	}
	if err != nil {
		slog.Warn("read the errors of a notebook run", "run", id, "error", err)
	}
	return list
}
