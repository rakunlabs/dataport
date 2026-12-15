package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/rakunlabs/hardloop"

	"github.com/rakunlabs/dataport/internal/store"
)

// notebookScheduleTick is how often replicas look for due schedules; the
// shortest cron interval is one minute.
const notebookScheduleTick = 15 * time.Second

type notebookScheduleView struct {
	*store.NotebookSchedule
	// NextRun is the next scheduled time in Unix milliseconds, 0 when off.
	NextRun int64 `json:"next_run"`
}

func scheduleView(v *store.NotebookSchedule) notebookScheduleView {
	out := notebookScheduleView{NotebookSchedule: v}
	if v.Enabled {
		if spec, err := hardloop.Parse(v.CronSpec); err == nil {
			out.NextRun = spec.Next(time.Now()).UnixMilli()
		}
	}
	return out
}

type notebookScheduleRequest struct {
	NotebookID string         `json:"notebook_id"`
	Name       string         `json:"name"`
	CronSpec   string         `json:"cron_spec"`
	Enabled    bool           `json:"enabled"`
	Published  bool           `json:"published"`
	Inputs     map[string]any `json:"inputs"`
}

func (s *Server) listNotebookSchedules(w http.ResponseWriter, r *http.Request) {
	user := currentUser(r)
	userID := user.ID
	if user.IsAdmin() {
		userID = ""
	}
	list, err := s.store.ListNotebookSchedules(r.Context(), userID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out := make([]notebookScheduleView, 0, len(list))
	for _, v := range list {
		out = append(out, scheduleView(v))
	}
	writeJSON(w, http.StatusOK, out)
}

// ownNotebookSchedule returns a schedule the user saved; admins reach all.
func (s *Server) ownNotebookSchedule(w http.ResponseWriter, r *http.Request) *store.NotebookSchedule {
	v, err := s.store.GetNotebookSchedule(r.Context(), r.PathValue("schedule"))
	if err == nil && v.UserID != currentUser(r).ID && !currentUser(r).IsAdmin() {
		err = store.ErrNotFound
	}
	if err != nil {
		writeStoreError(w, err)
		return nil
	}
	return v
}

func (s *Server) saveNotebookSchedule(w http.ResponseWriter, r *http.Request) {
	var req notebookScheduleRequest
	if !readJSON(w, r, &req) {
		return
	}
	v := &store.NotebookSchedule{UserID: currentUser(r).ID}
	if r.PathValue("schedule") != "" {
		if v = s.ownNotebookSchedule(w, r); v == nil {
			return
		}
	}
	req.Name, req.CronSpec = strings.TrimSpace(req.Name), strings.TrimSpace(req.CronSpec)
	if req.Name == "" || len(req.Name) > 200 {
		writeError(w, http.StatusBadRequest, "a name of up to 200 characters is required")
		return
	}
	if _, err := parseDocSchedule(req.CronSpec); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// The schedule runs as the user who saved it first, also when an admin
	// edits it, so that user must be able to run the notebook.
	owner := currentUser(r)
	if v.UserID != owner.ID {
		var err error
		if owner, err = s.store.GetUser(r.Context(), v.UserID); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	n, err := s.lookupNotebook(r.Context(), owner, req.NotebookID, "run", "")
	if err != nil {
		var denied *notebookPermissionError
		if errors.As(err, &denied) {
			writeError(w, http.StatusForbidden, denied.Error())
			return
		}
		writeStoreError(w, err)
		return
	}
	// A new, changed or turned-on schedule starts from now, without
	// catching up earlier times.
	if v.ID == "" || v.CronSpec != req.CronSpec || req.Enabled && !v.Enabled {
		v.LastSlot = time.Now().UnixMilli()
	}
	v.NotebookID, v.Name, v.CronSpec, v.Enabled, v.Published, v.Inputs = n.ID, req.Name, req.CronSpec, req.Enabled, req.Published, req.Inputs
	created := v.ID == ""
	if err := s.store.SaveNotebookSchedule(r.Context(), v); err != nil {
		writeStoreError(w, err)
		return
	}
	saved, err := s.store.GetNotebookSchedule(r.Context(), v.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, scheduleView(saved))
}

func (s *Server) deleteNotebookSchedule(w http.ResponseWriter, r *http.Request) {
	v := s.ownNotebookSchedule(w, r)
	if v == nil {
		return
	}
	if err := s.store.DeleteNotebookSchedule(r.Context(), v.ID); err != nil {
		writeStoreError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// runNotebookScheduleNow starts a schedule's run outside its times.
func (s *Server) runNotebookScheduleNow(w http.ResponseWriter, r *http.Request) {
	v := s.ownNotebookSchedule(w, r)
	if v == nil {
		return
	}
	if _, err := s.startScheduledRun(r.Context(), v); err != nil {
		writeNotebookError(w, err)
		return
	}
	saved, err := s.store.GetNotebookSchedule(r.Context(), v.ID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, scheduleView(saved))
}

// startScheduledRun runs the schedule's notebook in the background as its
// user, with that user's current access. Nobody is there to confirm, so
// writes needing a confirmation are refused. The outcome is recorded on the
// schedule.
func (s *Server) startScheduledRun(ctx context.Context, v *store.NotebookSchedule) (*store.NotebookRun, error) {
	run, err := s.beginScheduledRun(ctx, v)
	runID, msg := "", ""
	if run != nil {
		runID = run.ID
	}
	if err != nil {
		msg = err.Error()
	}
	if rerr := s.store.RecordNotebookScheduleRun(context.WithoutCancel(ctx), v.ID, runID, msg); rerr != nil {
		slog.Warn("record notebook schedule run", "schedule", v.ID, "error", rerr)
	}
	return run, err
}

func (s *Server) beginScheduledRun(ctx context.Context, v *store.NotebookSchedule) (*store.NotebookRun, error) {
	user, err := s.store.GetUser(ctx, v.UserID)
	if err != nil {
		return nil, err
	}
	if user.Disabled {
		return nil, refuse(http.StatusForbidden, "the schedule's user is disabled")
	}
	if !s.notebooksAllowed(ctx, user) {
		return nil, refuse(http.StatusForbidden, errNotebooksOff.Error())
	}
	n, err := s.lookupNotebook(ctx, user, v.NotebookID, "run", "")
	if err != nil {
		var denied *notebookPermissionError
		if errors.As(err, &denied) {
			return nil, refuse(http.StatusForbidden, denied.Error())
		}
		return nil, err
	}
	doc, version := n.Document, n.Version
	if v.Published {
		if n.Published == nil {
			return nil, refuse(http.StatusConflict, "the notebook is not published")
		}
		doc, version = *n.Published, n.PublishedVersion
	}
	req := notebookRunRequest{Data: v.Inputs, Background: true}
	_, run, err := s.beginNotebookRun(ctx, user, n, doc, version, req, runPolicy{noProductionWrites: true, source: "schedule"})
	return run, err
}

// dispatchNotebookSchedules starts every enabled schedule whose latest
// time this replica claims. A time missed while every replica was down
// runs once on the next look.
func (s *Server) dispatchNotebookSchedules(ctx context.Context, at time.Time) error {
	list, err := s.store.ListNotebookSchedules(ctx, "")
	if err != nil {
		return err
	}
	for _, v := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !v.Enabled {
			continue
		}
		spec, err := hardloop.Parse(v.CronSpec)
		if err != nil {
			continue
		}
		slot := spec.Prev(at.Add(time.Second))
		if slot.IsZero() || slot.UnixMilli() <= v.LastSlot {
			continue
		}
		claimed, err := s.store.ClaimNotebookSchedule(ctx, v.ID, slot.UnixMilli())
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		if _, err := s.startScheduledRun(s.notebookContext, v); err != nil {
			slog.Warn("scheduled notebook run did not start", "schedule", v.ID, "notebook", v.NotebookID, "error", err)
		}
	}
	return nil
}

func (s *Server) runNotebookSchedules(ctx context.Context) {
	ticker := time.NewTicker(notebookScheduleTick)
	defer ticker.Stop()
	for {
		if err := s.dispatchNotebookSchedules(ctx, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("notebook schedules", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
