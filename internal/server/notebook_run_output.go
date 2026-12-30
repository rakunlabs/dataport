package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// What programs print is saved while a run goes, so that a long or scheduled
// one can be followed and explained. It may hold data, so it is sealed and
// shown to who ran the notebook and admins, as the errors are.

const maxRunOutput = 64 << 10

type runPrint struct {
	Cell string `json:"cell"`
	// At is when it was printed, in Unix milliseconds.
	At   int64  `json:"at"`
	Text string `json:"text"`
}

// runOutput keeps the last lines printed, as those tell how far a run came.
type runOutput struct {
	// saving keeps an older save from landing after a newer one.
	saving  sync.Mutex
	mu      sync.Mutex
	lines   []runPrint
	size    int
	dropped int
	changed bool
}

func (o *runOutput) add(cell, text string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(text) > maxRunOutput/2 {
		text = strings.ToValidUTF8(text[:maxRunOutput/2], "") + "…"
	}
	o.lines = append(o.lines, runPrint{Cell: cell, At: time.Now().UnixMilli(), Text: text})
	// Every line counts for more than its text, or empty ones had no bound.
	o.size += len(text) + 64
	for o.size > maxRunOutput {
		o.size -= len(o.lines[0].Text) + 64
		o.lines = o.lines[1:]
		o.dropped++
	}
	o.changed = true
}

// take gives the lines when they changed since the last time.
func (o *runOutput) take() ([]runPrint, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.changed {
		return nil, false
	}
	o.changed = false
	var out []runPrint
	if o.dropped > 0 {
		out = append(out, runPrint{Cell: o.lines[0].Cell, Text: fmt.Sprintf("… %d earlier lines left out", o.dropped)})
	}
	return append(out, o.lines...), true
}

func (s *Server) keepRunOutput(ctx context.Context, id string, o *runOutput) {
	o.saving.Lock()
	defer o.saving.Unlock()
	lines, ok := o.take()
	if !ok {
		return
	}
	raw, err := json.Marshal(lines)
	if err == nil {
		var sealed string
		if sealed, err = s.cipher.Encrypt(string(raw)); err == nil {
			err = s.store.SetNotebookRunOutput(ctx, id, sealed)
		}
	}
	if err != nil {
		slog.Warn("save the output of a notebook run", "run", id, "error", err)
		o.mu.Lock()
		o.changed = true
		o.mu.Unlock()
	}
}

// runOutput reads it; the caller has checked who asks.
func (s *Server) runOutput(ctx context.Context, id string) []runPrint {
	sealed, err := s.store.NotebookRunOutput(ctx, id)
	if err != nil || sealed == "" {
		return nil
	}
	var list []runPrint
	raw, err := s.cipher.Decrypt(sealed)
	if err == nil {
		err = json.Unmarshal([]byte(raw), &list)
	}
	if err != nil {
		slog.Warn("read the output of a notebook run", "run", id, "error", err)
	}
	return list
}
