package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// ScheduleMail is how a schedule words its emails. The texts are templates;
// an empty one sends the standard text.
type ScheduleMail struct {
	// Success sends an email for a completed run too.
	Success        bool   `json:"success"`
	Subject        string `json:"subject"`
	Text           string `json:"text"`
	SuccessSubject string `json:"success_subject"`
	SuccessText    string `json:"success_text"`
	// HTML marks both texts as HTML.
	HTML bool `json:"html"`
}

// NotebookSchedule runs a notebook on a cron schedule, in the background,
// with the access of the user who saved it.
type NotebookSchedule struct {
	ID         string         `json:"id"`
	NotebookID string         `json:"notebook_id"`
	UserID     string         `json:"user_id"`
	Name       string         `json:"name"`
	CronSpec   string         `json:"cron_spec"`
	Enabled    bool           `json:"enabled"`
	Published  bool           `json:"published"`
	Inputs     map[string]any `json:"inputs"`
	// RunAs is the service user the schedule runs as, empty for UserID, and
	// RunAsVersion the published version an admin approved for it.
	RunAs        string `json:"run_as"`
	RunAsVersion int    `json:"run_as_version"`
	// NotifyEmails are told about a failed run besides the server's own.
	NotifyEmails []string     `json:"notify_emails"`
	NotifyMail   ScheduleMail `json:"notify_mail"`
	// AllowEveryRow lets its runs change every row of a table.
	AllowEveryRow bool `json:"allow_every_row"`
	// Retries is how often a failed run is tried again, RetryMinutes after
	// it failed. Attempt counts them, and RetryAt is when the next is due.
	Retries      int   `json:"retries"`
	RetryMinutes int   `json:"retry_minutes"`
	Attempt      int   `json:"attempt"`
	RetryAt      int64 `json:"retry_at"`
	// AlertAfterHours tells when no run completed for that long, since the
	// last success or WatchSince. Overdue is set once it was told.
	AlertAfterHours int   `json:"alert_after_hours"`
	LastSuccessAt   int64 `json:"last_success_at"`
	WatchSince      int64 `json:"-"`
	Overdue         bool  `json:"overdue"`
	// SettledRun is the last run whose outcome was dealt with.
	SettledRun string `json:"-"`
	LastSlot   int64  `json:"-"`
	LastRunID  string `json:"last_run_id"`
	LastRunAt  int64  `json:"last_run_at"`
	LastError  string `json:"last_error"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`

	// Read with the schedule for display.
	NotebookName     string `json:"notebook_name"`
	NotebookPath     string `json:"notebook_path"`
	Username         string `json:"username"`
	RunAsName        string `json:"run_as_name"`
	PublishedVersion int    `json:"published_version"`
	LastRunStatus    string `json:"last_run_status"`
}

const notebookScheduleSelect = "SELECT s.id, s.notebook_id, s.user_id, s.name, s.cron_spec, s.enabled, s.published, s.inputs, s.last_slot, s.last_run_id, s.last_run_at, s.last_error, s.created_at, s.updated_at, " +
	"n.name, n.path, u.username, COALESCE(r.status, ''), s.run_as, s.run_as_version, s.notify_emails, COALESCE(a.username, ''), n.published_version, s.allow_every_row, s.notify_mail, s.retries, s.retry_minutes, s.attempt, s.retry_at, s.settled_run, s.alert_after_hours, s.last_success_at, s.watch_since, s.overdue"

func (s *Store) notebookScheduleFrom() string {
	return " FROM " + s.t("notebook_schedules") + " s JOIN " + s.t("notebooks") + " n ON n.id = s.notebook_id JOIN " + s.t("users") +
		" u ON u.id = s.user_id LEFT JOIN " + s.t("notebook_runs") + " r ON r.id = s.last_run_id LEFT JOIN " + s.t("users") + " a ON a.id = s.run_as"
}

func scanNotebookSchedule(row interface{ Scan(...any) error }) (*NotebookSchedule, error) {
	var (
		v                  NotebookSchedule
		enabled, published int
		everyRow           int
		overdue            int
		inputs, emails     string
		mail               string
	)
	err := row.Scan(&v.ID, &v.NotebookID, &v.UserID, &v.Name, &v.CronSpec, &enabled, &published, &inputs, &v.LastSlot, &v.LastRunID, &v.LastRunAt, &v.LastError, &v.CreatedAt, &v.UpdatedAt,
		&v.NotebookName, &v.NotebookPath, &v.Username, &v.LastRunStatus, &v.RunAs, &v.RunAsVersion, &emails, &v.RunAsName, &v.PublishedVersion, &everyRow, &mail, &v.Retries, &v.RetryMinutes, &v.Attempt, &v.RetryAt, &v.SettledRun, &v.AlertAfterHours, &v.LastSuccessAt, &v.WatchSince, &overdue)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.Enabled, v.Published, v.AllowEveryRow = enabled != 0, published != 0, everyRow != 0
	v.Overdue = overdue != 0
	v.NotifyEmails = []string{}
	if emails != "" {
		if err := json.Unmarshal([]byte(emails), &v.NotifyEmails); err != nil {
			return nil, err
		}
	}
	if mail != "" {
		if err := json.Unmarshal([]byte(mail), &v.NotifyMail); err != nil {
			return nil, err
		}
	}
	v.Inputs = map[string]any{}
	if inputs != "" {
		if err := json.Unmarshal([]byte(inputs), &v.Inputs); err != nil {
			return nil, err
		}
	}
	return &v, nil
}

func (s *Store) GetNotebookSchedule(ctx context.Context, id string) (*NotebookSchedule, error) {
	return scanNotebookSchedule(s.queryRow(ctx, notebookScheduleSelect+s.notebookScheduleFrom()+" WHERE s.id = ?", id))
}

// ListNotebookSchedules returns the user's schedules, or every schedule
// when userID is empty.
func (s *Store) ListNotebookSchedules(ctx context.Context, userID string) ([]*NotebookSchedule, error) {
	q := notebookScheduleSelect + s.notebookScheduleFrom()
	var args []any
	if userID != "" {
		q += " WHERE s.user_id = ?"
		args = append(args, userID)
	}
	rows, err := s.query(ctx, q+" ORDER BY n.name, s.name", args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	list := []*NotebookSchedule{}
	for rows.Next() {
		v, err := scanNotebookSchedule(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, v)
	}
	return list, rows.Err()
}

// SaveNotebookSchedule creates a schedule when it has no ID, else updates
// it. LastSlot is saved as given, so a new or changed schedule starts from
// the caller's choice rather than catching up.
func (s *Store) SaveNotebookSchedule(ctx context.Context, v *NotebookSchedule) error {
	if v.Inputs == nil {
		v.Inputs = map[string]any{}
	}
	inputs, err := json.Marshal(v.Inputs)
	if err != nil {
		return err
	}
	if v.NotifyEmails == nil {
		v.NotifyEmails = []string{}
	}
	emails, err := json.Marshal(v.NotifyEmails)
	if err != nil {
		return err
	}
	mail, err := json.Marshal(v.NotifyMail)
	if err != nil {
		return err
	}
	v.UpdatedAt = now()
	if v.ID == "" {
		v.ID, v.CreatedAt = NewID(), v.UpdatedAt
		_, err := s.exec(ctx, "INSERT INTO "+s.t("notebook_schedules")+" (id, notebook_id, user_id, name, cron_spec, enabled, published, inputs, last_slot, created_at, updated_at, run_as, run_as_version, notify_emails, allow_every_row, notify_mail, retries, retry_minutes, alert_after_hours, watch_since) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			v.ID, v.NotebookID, v.UserID, v.Name, v.CronSpec, b2i(v.Enabled), b2i(v.Published), string(inputs), v.LastSlot, v.CreatedAt, v.UpdatedAt, v.RunAs, v.RunAsVersion, string(emails), b2i(v.AllowEveryRow), string(mail), v.Retries, v.RetryMinutes, v.AlertAfterHours, v.WatchSince)
		return err
	}
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET notebook_id = ?, name = ?, cron_spec = ?, enabled = ?, published = ?, inputs = ?, last_slot = ?, updated_at = ?, run_as = ?, run_as_version = ?, notify_emails = ?, allow_every_row = ?, notify_mail = ?, retries = ?, retry_minutes = ?, alert_after_hours = ?, watch_since = ?, overdue = ?, attempt = 0, retry_at = 0 WHERE id = ?",
		v.NotebookID, v.Name, v.CronSpec, b2i(v.Enabled), b2i(v.Published), string(inputs), v.LastSlot, v.UpdatedAt, v.RunAs, v.RunAsVersion, string(emails), b2i(v.AllowEveryRow), string(mail), v.Retries, v.RetryMinutes, v.AlertAfterHours, v.WatchSince, b2i(v.Overdue), v.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteNotebookSchedule(ctx context.Context, id string) error {
	_, err := s.exec(ctx, "DELETE FROM "+s.t("notebook_schedules")+" WHERE id = ?", id)
	return err
}

// ClaimNotebookSchedule takes the scheduled time slot for this replica. It
// reports false when the slot was already claimed, here or elsewhere.
func (s *Store) ClaimNotebookSchedule(ctx context.Context, id string, slot int64) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_slot = ?, attempt = 0, retry_at = 0 WHERE id = ? AND enabled = 1 AND last_slot < ?", slot, id, slot)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetNotebookScheduleRetry sets which attempt runs or, with at, waits.
func (s *Store) SetNotebookScheduleRetry(ctx context.Context, id string, attempt int, at int64) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET attempt = ?, retry_at = ? WHERE id = ?", attempt, at, id)
	return err
}

// ClaimNotebookScheduleRetry takes the attempt due at at for this replica.
func (s *Store) ClaimNotebookScheduleRetry(ctx context.Context, id string, at int64) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET retry_at = 0 WHERE id = ? AND enabled = 1 AND retry_at = ?", id, at)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SettleNotebookScheduleRun reports true to the one caller that deals with
// the outcome of a run.
func (s *Store) SettleNotebookScheduleRun(ctx context.Context, id, runID string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET settled_run = ? WHERE id = ? AND settled_run <> ?", runID, id, runID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SucceedNotebookSchedule records that a run completed at at.
func (s *Store) SucceedNotebookSchedule(ctx context.Context, id string, at int64) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_success_at = ?, overdue = 0 WHERE id = ? AND last_success_at < ?", at, id, at)
	return err
}

// ClaimOverdueNotebookSchedule reports true to the one replica that tells of
// a schedule without a success; not when one came after v was read.
func (s *Store) ClaimOverdueNotebookSchedule(ctx context.Context, v *NotebookSchedule) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET overdue = 1 WHERE id = ? AND enabled = 1 AND overdue = 0 AND last_success_at = ? AND watch_since = ?", v.ID, v.LastSuccessAt, v.WatchSince)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// NoteNotebookSchedule saves why a time was skipped, leaving the last run.
func (s *Store) NoteNotebookSchedule(ctx context.Context, id, msg string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_error = ? WHERE id = ?", msg, id)
	return err
}

// RecordNotebookScheduleRun saves the run a schedule started, or why it
// did not start.
func (s *Store) RecordNotebookScheduleRun(ctx context.Context, id, runID, runErr string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_run_id = ?, last_run_at = ?, last_error = ? WHERE id = ?", runID, now(), runErr, id)
	return err
}
