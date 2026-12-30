package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"

	"github.com/rakunlabs/dataport/internal/store"
)

// Programs remember values between runs in ctx.state, such as the last id
// they loaded. The state belongs to the notebook, is kept sealed and is
// saved key by key, so runs that change other keys do not disturb each
// other.

const maxNotebookState = 1 << 20

// notebookState opens the state of a notebook. One that cannot be read is an
// error: starting from nothing would load everything again.
func (s *Server) notebookState(ctx context.Context, id string) (values map[string]any, version, updatedAt int64, err error) {
	sealed, version, updatedAt, err := s.store.NotebookState(ctx, id)
	values = map[string]any{}
	if err != nil || sealed == "" {
		return values, version, updatedAt, err
	}
	raw, err := s.cipher.Decrypt(sealed)
	if err != nil {
		return nil, version, updatedAt, errors.New("what the notebook remembers cannot be read with this server's secret key")
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	return values, version, updatedAt, dec.Decode(&values)
}

func (s *Server) sealState(values map[string]any) (string, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	if len(raw) > maxNotebookState {
		return "", errors.New("the notebook remembers at most 1 MiB; write larger data to a table")
	}
	return s.cipher.Encrypt(string(raw))
}

func sameJSON(a, b any) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// changeState saves what differs between base and next over the saved state.
// A key another run changed since base was read is an error.
func (s *Server) changeState(ctx context.Context, id string, base, next map[string]any) error {
	changed := map[string]bool{}
	for k, v := range next {
		if old, ok := base[k]; !ok || !sameJSON(old, v) {
			changed[k] = true
		}
	}
	for k := range base {
		if _, ok := next[k]; !ok {
			changed[k] = true
		}
	}
	if len(changed) == 0 {
		return nil
	}
	for range 10 {
		saved, version, _, err := s.notebookState(ctx, id)
		if err != nil {
			return err
		}
		for k := range changed {
			now, isSaved := saved[k]
			old, wasSaved := base[k]
			if isSaved != wasSaved || !sameJSON(now, old) {
				return fmt.Errorf("another run changed %q meanwhile, so it was not saved", k)
			}
			if v, ok := next[k]; ok {
				saved[k] = v
			} else {
				delete(saved, k)
			}
		}
		sealed, err := s.sealState(saved)
		if err != nil {
			return err
		}
		if ok, err := s.store.SetNotebookState(ctx, id, sealed, version); err != nil || ok {
			return err
		}
	}
	return errors.New("other runs keep changing what the notebook remembers; it was not saved")
}

// loadState reads the state once per run; later programs of the run see what
// earlier ones left in it.
func (x *notebookRunner) loadState(ctx context.Context) (map[string]any, error) {
	if x.stateBase == nil {
		values, _, _, err := x.s.notebookState(ctx, x.n.ID)
		if err != nil {
			return nil, err
		}
		x.stateBase, x.state = values, maps.Clone(values)
	}
	return x.state, nil
}

func (x *notebookRunner) saveState(ctx context.Context) error {
	if x.stateBase == nil || sameJSON(x.stateBase, x.state) {
		return nil
	}
	if x.p.readOnly {
		return errors.New("ctx.state: this run may only read, so it cannot change what the notebook remembers")
	}
	if err := x.s.changeState(ctx, x.n.ID, x.stateBase, x.state); err != nil {
		return fmt.Errorf("ctx.state: %w", err)
	}
	x.stateBase = maps.Clone(x.state)
	return nil
}

func (h *programHost) State(values map[string]any, now bool) error {
	h.x.state = values
	if !now || h.req.Preview {
		return nil
	}
	return h.x.saveState(h.ctx)
}

type notebookStateView struct {
	Values    map[string]any `json:"values"`
	Version   int64          `json:"version"`
	UpdatedAt int64          `json:"updated_at"`
}

// notebookStateAction shows or replaces the state for whoever may edit the
// notebook, as they could have its program do.
func (s *Server) notebookStateAction(w http.ResponseWriter, r *http.Request) {
	n := s.notebookFor(w, r, "edit")
	if n == nil {
		return
	}
	if r.Method == http.MethodPut {
		var req notebookStateView
		if !readJSON(w, r, &req) {
			return
		}
		if err := s.replaceState(r.Context(), n, req.Values, req.Version); err != nil {
			writeNotebookError(w, err)
			return
		}
	}
	values, version, updatedAt, err := s.notebookState(r.Context(), n.ID)
	if err != nil {
		writeNotebookError(w, refuse(http.StatusConflict, err.Error()))
		return
	}
	writeJSON(w, http.StatusOK, notebookStateView{values, version, updatedAt})
}

// replaceState saves values over the state seen at version.
func (s *Server) replaceState(ctx context.Context, n *store.Notebook, values map[string]any, version int64) error {
	if values == nil {
		values = map[string]any{}
	}
	sealed, err := s.sealState(values)
	if err != nil {
		return refuse(http.StatusBadRequest, err.Error())
	}
	ok, err := s.store.SetNotebookState(ctx, n.ID, sealed, version)
	if err == nil && !ok {
		err = refuse(http.StatusConflict, "a run changed what the notebook remembers meanwhile; load it again")
	}
	return err
}
