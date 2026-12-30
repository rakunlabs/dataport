package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/rakunlabs/hardloop"

	"github.com/rakunlabs/dataport/internal/store"
)

// notebookScheduleTick is how often replicas look for due schedules; the
// shortest cron interval is one minute.
const notebookScheduleTick = 15 * time.Second

const maxScheduleRetries = 10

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
	// RunAs names a service user by id; only an admin sets it, for the
	// published version RunAsVersion.
	RunAs        string   `json:"run_as"`
	RunAsVersion int      `json:"run_as_version"`
	NotifyEmails []string `json:"notify_emails"`
	// NotifyMail words the emails and sends one for completed runs.
	NotifyMail store.ScheduleMail `json:"notify_mail"`
	// Retries runs a failed run again, RetryMinutes after it failed.
	Retries      int `json:"retries"`
	RetryMinutes int `json:"retry_minutes"`
	// AlertAfterHours tells when no run completed for that long; 0 is off.
	AlertAfterHours int `json:"alert_after_hours"`
	// AllowEveryRow lets its runs change every row of a table.
	AllowEveryRow bool `json:"allow_every_row"`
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

// shownScheduleRuns is how many coming times are listed.
const shownScheduleRuns = 5

// nextScheduleRuns lists the next times of a cron expression being written,
// with the offset of the zone it counts in.
func (s *Server) nextScheduleRuns(w http.ResponseWriter, r *http.Request) {
	cron := strings.TrimSpace(r.URL.Query().Get("cron"))
	if _, err := parseDocSchedule(cron); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, nextRuns(cron))
}

// nextRuns gives the next times of a cron expression, none for a broken one.
func nextRuns(cron string) []string {
	out := []string{}
	spec, err := hardloop.Parse(cron)
	if err != nil {
		return out
	}
	zone, at := cronZone(cron), time.Now()
	for range shownScheduleRuns {
		if at = spec.Next(at); at.IsZero() {
			break
		}
		out = append(out, at.In(zone).Format(time.RFC3339))
	}
	return out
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
	created := v.ID == ""
	saved, err := s.storeNotebookSchedule(r.Context(), currentUser(r), v, req)
	if err != nil {
		writeNotebookError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, scheduleView(saved))
}

// storeNotebookSchedule checks and saves what user asks for v, a schedule
// they may change or a new one.
func (s *Server) storeNotebookSchedule(ctx context.Context, user *store.User, v *store.NotebookSchedule, req notebookScheduleRequest) (*store.NotebookSchedule, error) {
	req.Name, req.CronSpec = strings.TrimSpace(req.Name), strings.TrimSpace(req.CronSpec)
	if req.Name == "" || len(req.Name) > 200 {
		return nil, refuse(http.StatusBadRequest, "a name of up to 200 characters is required")
	}
	if _, err := parseDocSchedule(req.CronSpec); err != nil {
		return nil, refuse(http.StatusBadRequest, err.Error())
	}
	if req.RetryMinutes == 0 {
		req.RetryMinutes = 5
	}
	if req.Retries < 0 || req.Retries > maxScheduleRetries || req.RetryMinutes < 1 || req.RetryMinutes > 1440 {
		return nil, refuse(http.StatusBadRequest, "a failed run can be tried again up to 10 times, 1 to 1440 minutes apart")
	}
	if err := checkAlertAfter(req.CronSpec, req.AlertAfterHours); err != nil {
		return nil, refuse(http.StatusBadRequest, err.Error())
	}
	emails, err := checkEmails(req.NotifyEmails)
	if err != nil {
		return nil, refuse(http.StatusBadRequest, err.Error())
	}
	// Whoever changes such a schedule decides what runs with the service
	// user's access.
	if (req.RunAs != "" || v.RunAs != "") && !user.IsAdmin() {
		return nil, refuse(http.StatusForbidden, "only an administrator can change a schedule that runs as a service user")
	}
	if req.RunAs != "" && !req.Published {
		return nil, refuse(http.StatusBadRequest, "a service user runs published versions only")
	}
	// The schedule runs as the user who saved it first, also when an admin
	// edits it, so that user must be able to run the notebook.
	owner := user
	switch {
	case req.RunAs != "":
		owner, err = s.serviceUser(ctx, req.RunAs)
	case v.UserID != owner.ID:
		owner, err = s.store.GetUser(ctx, v.UserID)
	}
	if err != nil {
		return nil, err
	}
	n, err := s.lookupNotebook(ctx, owner, req.NotebookID, "run", "")
	if err != nil {
		var denied *notebookPermissionError
		if errors.As(err, &denied) {
			return nil, refuse(http.StatusForbidden, denied.Error())
		}
		return nil, err
	}
	if req.NotifyMail.Success && len(emails) == 0 {
		return nil, refuse(http.StatusBadRequest, "enter who gets the email about completed runs")
	}
	if customMail(req.NotifyMail) && mailChanged(v, n.ID, req.NotifyMail, emails) {
		if err := s.mayWordMail(ctx, user, emails); err != nil {
			return nil, err
		}
		sample := store.NotebookSchedule{Name: req.Name, CronSpec: req.CronSpec, NotebookName: n.Name, NotebookPath: n.Path, Inputs: req.Inputs, NotifyMail: req.NotifyMail}
		if err := checkScheduleMail(ctx, sample, scheduledDocument(n, req.Published)); err != nil {
			return nil, err
		}
	}
	// An approval is for the version the admin saw. An older one may stay,
	// so a schedule can be edited without approving, but does not run.
	version := 0
	if req.RunAs != "" {
		kept := v.RunAs == req.RunAs && v.NotebookID == n.ID && v.RunAsVersion == req.RunAsVersion
		if version = req.RunAsVersion; version == 0 || version != n.PublishedVersion && !kept {
			return nil, refuse(http.StatusConflict, "the published version changed; review it before approving it for the service user")
		}
	}
	// A new, changed or turned-on schedule starts from now, without
	// catching up earlier times.
	if v.ID == "" || v.CronSpec != req.CronSpec || req.Enabled && !v.Enabled {
		v.LastSlot = time.Now().UnixMilli()
	}
	// The watch begins anew with what it watches.
	if v.ID == "" || v.NotebookID != n.ID || v.CronSpec != req.CronSpec || v.AlertAfterHours != req.AlertAfterHours || req.Enabled && !v.Enabled {
		v.WatchSince, v.Overdue = time.Now().UnixMilli(), false
	}
	v.NotebookID, v.Name, v.CronSpec, v.Enabled, v.Published, v.Inputs = n.ID, req.Name, req.CronSpec, req.Enabled, req.Published, req.Inputs
	v.RunAs, v.RunAsVersion, v.NotifyEmails, v.AllowEveryRow = req.RunAs, version, emails, req.AllowEveryRow
	v.NotifyMail, v.Retries, v.RetryMinutes = req.NotifyMail, req.Retries, req.RetryMinutes
	v.AlertAfterHours = req.AlertAfterHours
	if err := s.store.SaveNotebookSchedule(ctx, v); err != nil {
		return nil, err
	}
	return s.store.GetNotebookSchedule(ctx, v.ID)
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

// serviceUser loads the user a schedule runs as.
func (s *Server) serviceUser(ctx context.Context, id string) (*store.User, error) {
	u, err := s.store.GetUser(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && !u.Service {
		return nil, refuse(http.StatusBadRequest, "the schedule's service user does not exist")
	}
	return u, err
}

// runNotebookScheduleNow starts a schedule's run outside its times.
func (s *Server) runNotebookScheduleNow(w http.ResponseWriter, r *http.Request) {
	v := s.ownNotebookSchedule(w, r)
	if v == nil {
		return
	}
	if err := s.runScheduleNow(r.Context(), v); err != nil {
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

// runScheduleNow runs a schedule outside its times, once: nobody waits for
// another attempt of it.
func (s *Server) runScheduleNow(ctx context.Context, v *store.NotebookSchedule) error {
	if s.scheduleBusy(ctx, v) {
		return refuse(http.StatusConflict, "the last run of this schedule still goes")
	}
	if err := s.store.SetNotebookScheduleRetry(ctx, v.ID, v.Retries, 0); err != nil {
		return err
	}
	once := *v
	once.Attempt, once.Retries = 0, 0
	_, err := s.startScheduledRun(ctx, &once)
	return err
}

// scheduleBusy reports a schedule whose last run still goes. Two at once
// could undo each other, as when both empty a table and fill it.
func (s *Server) scheduleBusy(ctx context.Context, v *store.NotebookSchedule) bool {
	if v.LastRunID == "" {
		return false
	}
	run, err := s.store.GetNotebookRun(ctx, v.LastRunID)
	return err == nil && run.Status == "running"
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
	var user *store.User
	var err error
	if v.RunAs != "" {
		user, err = s.serviceUser(ctx, v.RunAs)
	} else {
		user, err = s.store.GetUser(ctx, v.UserID)
	}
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
	if v.RunAs != "" && (!v.Published || version != v.RunAsVersion) {
		return nil, refuse(http.StatusConflict, "the notebook was published again; an administrator has to approve the new version for the service user")
	}
	req := notebookRunRequest{Data: v.Inputs, Background: true}
	_, run, err := s.beginNotebookRun(ctx, user, n, doc, version, req, runPolicy{
		noProductionWrites: true, source: "schedule", scheduled: true, allowEveryRow: v.AllowEveryRow,
		done: func(out notebookResult) { s.scheduledRunDone(v, doc, out) },
	})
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
		s.settleLostRun(ctx, v)
		s.checkOverdue(ctx, v, at)
		spec, err := hardloop.Parse(v.CronSpec)
		if err != nil {
			continue
		}
		slot := spec.Prev(at.Add(time.Second))
		if slot.IsZero() || slot.UnixMilli() <= v.LastSlot {
			if err := s.retrySchedule(ctx, v, at); err != nil {
				return err
			}
			continue
		}
		claimed, err := s.store.ClaimNotebookSchedule(ctx, v.ID, slot.UnixMilli())
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		v.Attempt = 0
		if s.scheduleBusy(ctx, v) {
			s.skipSchedule(ctx, v, slot)
			continue
		}
		s.startDueRun(v)
	}
	return nil
}

func (s *Server) startDueRun(v *store.NotebookSchedule) {
	if _, err := s.startScheduledRun(s.notebookContext, v); err != nil {
		slog.Warn("scheduled notebook run did not start", "schedule", v.ID, "notebook", v.NotebookID, "attempt", v.Attempt, "error", err)
		s.notifyFailedStart(v, err)
	}
}

// skipSchedule leaves out a time because the run before still goes. It is
// reported once per run.
func (s *Server) skipSchedule(ctx context.Context, v *store.NotebookSchedule, slot time.Time) {
	msg := "the run due at " + slot.In(cronZone(v.CronSpec)).Format("2006-01-02 15:04 MST") + " was skipped, as the one before still goes"
	slog.Warn("scheduled notebook run skipped", "schedule", v.ID, "notebook", v.NotebookID, "running", v.LastRunID)
	if err := s.store.NoteNotebookSchedule(ctx, v.ID, msg); err != nil {
		slog.Warn("record notebook schedule run", "schedule", v.ID, "error", err)
	}
	if v.LastError == "" {
		s.notifyInBackground(scheduleNotice(v, notebookResult{Status: "skipped", Error: msg, Cells: []notebookCellResult{}}))
	}
}

const maxAlertHours = 366 * 24

// checkAlertAfter refuses a limit shorter than the pauses the schedule has by
// itself, such as a weekend, which would raise false alarms.
func checkAlertAfter(cron string, hours int) error {
	if hours == 0 {
		return nil
	}
	if hours < 1 || hours > maxAlertHours {
		return errors.New("the time without a success must be 1 to 8784 hours")
	}
	spec, err := hardloop.Parse(cron)
	if err != nil {
		return err
	}
	first := spec.Next(time.Now())
	last, longest := first, time.Duration(0)
	// Eight days hold every pause of a week, and 13 times those of a year.
	for i := 0; i < 12000 && (i < 13 || last.Sub(first) < 8*24*time.Hour); i++ {
		next := spec.Next(last)
		if next.IsZero() {
			break
		}
		longest, last = max(longest, next.Sub(last)), next
	}
	if time.Duration(hours)*time.Hour <= longest {
		return fmt.Errorf("the schedule itself pauses for up to %d hours; tell only after more than that without a success", int(math.Ceil(longest.Hours())))
	}
	return nil
}

// checkOverdue tells once when no run completed for as long as the schedule
// allows, for whatever reason: failures, skipped times or none at all.
func (s *Server) checkOverdue(ctx context.Context, v *store.NotebookSchedule, at time.Time) {
	// A server may have stopped right after a run completed.
	if v.LastRunStatus == "completed" && v.LastRunAt > v.LastSuccessAt {
		if err := s.store.SucceedNotebookSchedule(ctx, v.ID, v.LastRunAt); err != nil {
			slog.Warn("record a completed notebook schedule", "schedule", v.ID, "error", err)
			return
		}
		v.LastSuccessAt, v.Overdue = v.LastRunAt, false
	}
	since := time.UnixMilli(max(v.LastSuccessAt, v.WatchSince))
	if v.AlertAfterHours == 0 || v.Overdue || at.Sub(since) < time.Duration(v.AlertAfterHours)*time.Hour {
		return
	}
	if ok, err := s.store.ClaimOverdueNotebookSchedule(ctx, v); err != nil || !ok {
		return
	}
	shown := since.In(cronZone(v.CronSpec)).Format("2006-01-02 15:04 MST")
	msg := "no run has completed since " + shown
	if v.LastSuccessAt == 0 {
		msg = "no run has completed yet; watched since " + shown
	}
	f := scheduleNotice(v, notebookResult{Status: "overdue", Error: msg, Cells: []notebookCellResult{}})
	f.Event, f.attempts = "notebook.schedule.overdue", 0
	f.Text = fmt.Sprintf("Scheduled notebook %q (%s) is overdue: %s", v.NotebookName, v.Name, msg)
	s.notifyInBackground(f)
}

// retrySchedule starts the attempt that is due.
func (s *Server) retrySchedule(ctx context.Context, v *store.NotebookSchedule, at time.Time) error {
	if v.RetryAt == 0 || v.RetryAt > at.UnixMilli() || s.scheduleBusy(ctx, v) {
		return nil
	}
	claimed, err := s.store.ClaimNotebookScheduleRetry(ctx, v.ID, v.RetryAt)
	if err == nil && claimed {
		s.startDueRun(v)
	}
	return err
}

// tryAgain plans the next attempt after a failure. It reports false when
// none is left, or the schedule runs again before it anyway.
func (s *Server) tryAgain(ctx context.Context, v *store.NotebookSchedule) bool {
	if v.Attempt >= v.Retries {
		return false
	}
	// Turned off during the run, it is not tried again.
	if current, err := s.store.GetNotebookSchedule(ctx, v.ID); err != nil || !current.Enabled {
		return false
	}
	now := time.Now()
	at := now.Add(time.Duration(v.RetryMinutes) * time.Minute)
	if spec, err := hardloop.Parse(v.CronSpec); err != nil || !spec.Next(now).After(at) {
		return false
	}
	if err := s.store.SetNotebookScheduleRetry(ctx, v.ID, v.Attempt+1, at.UnixMilli()); err != nil {
		slog.Error("plan another attempt of a notebook schedule", "schedule", v.ID, "error", err)
		return false
	}
	return true
}

// settleLostRun deals with a last run whose server went away, which could
// not report it itself.
func (s *Server) settleLostRun(ctx context.Context, v *store.NotebookSchedule) {
	if v.LastRunID == "" || v.LastRunStatus != "failed" || v.SettledRun == v.LastRunID {
		return
	}
	run, err := s.store.GetNotebookRun(ctx, v.LastRunID)
	if err != nil {
		return
	}
	out := notebookResult{ID: run.ID, Status: "failed", Cells: []notebookCellResult{}}
	if json.Unmarshal(run.Info, &out) != nil || out.Error != store.RunLost {
		return
	}
	if ok, err := s.store.SettleNotebookScheduleRun(ctx, v.ID, run.ID); err != nil || !ok || run.CancelRequested {
		return
	}
	if s.tryAgain(ctx, v) {
		// The dispatcher goes on with this copy.
		v.Attempt++
		return
	}
	out.ID, out.Status, out.Error = run.ID, "failed", "the server stopped during the run"
	s.notifyInBackground(scheduleNotice(v, out))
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
