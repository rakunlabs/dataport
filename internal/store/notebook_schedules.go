package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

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
	LastSlot   int64          `json:"-"`
	LastRunID  string         `json:"last_run_id"`
	LastRunAt  int64          `json:"last_run_at"`
	LastError  string         `json:"last_error"`
	CreatedAt  int64          `json:"created_at"`
	UpdatedAt  int64          `json:"updated_at"`

	// Read with the schedule for display.
	NotebookName  string `json:"notebook_name"`
	NotebookPath  string `json:"notebook_path"`
	Username      string `json:"username"`
	LastRunStatus string `json:"last_run_status"`
}

const notebookScheduleSelect = "SELECT s.id, s.notebook_id, s.user_id, s.name, s.cron_spec, s.enabled, s.published, s.inputs, s.last_slot, s.last_run_id, s.last_run_at, s.last_error, s.created_at, s.updated_at, " +
	"n.name, n.path, u.username, COALESCE(r.status, '')"

func (s *Store) notebookScheduleFrom() string {
	return " FROM " + s.t("notebook_schedules") + " s JOIN " + s.t("notebooks") + " n ON n.id = s.notebook_id JOIN " + s.t("users") +
		" u ON u.id = s.user_id LEFT JOIN " + s.t("notebook_runs") + " r ON r.id = s.last_run_id"
}

func scanNotebookSchedule(row interface{ Scan(...any) error }) (*NotebookSchedule, error) {
	var (
		v                  NotebookSchedule
		enabled, published int
		inputs             string
	)
	err := row.Scan(&v.ID, &v.NotebookID, &v.UserID, &v.Name, &v.CronSpec, &enabled, &published, &inputs, &v.LastSlot, &v.LastRunID, &v.LastRunAt, &v.LastError, &v.CreatedAt, &v.UpdatedAt,
		&v.NotebookName, &v.NotebookPath, &v.Username, &v.LastRunStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	v.Enabled, v.Published = enabled != 0, published != 0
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
	v.UpdatedAt = now()
	if v.ID == "" {
		v.ID, v.CreatedAt = NewID(), v.UpdatedAt
		_, err := s.exec(ctx, "INSERT INTO "+s.t("notebook_schedules")+" (id, notebook_id, user_id, name, cron_spec, enabled, published, inputs, last_slot, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			v.ID, v.NotebookID, v.UserID, v.Name, v.CronSpec, b2i(v.Enabled), b2i(v.Published), string(inputs), v.LastSlot, v.CreatedAt, v.UpdatedAt)
		return err
	}
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET notebook_id = ?, name = ?, cron_spec = ?, enabled = ?, published = ?, inputs = ?, last_slot = ?, updated_at = ? WHERE id = ?",
		v.NotebookID, v.Name, v.CronSpec, b2i(v.Enabled), b2i(v.Published), string(inputs), v.LastSlot, v.UpdatedAt, v.ID)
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
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_slot = ? WHERE id = ? AND enabled = 1 AND last_slot < ?", slot, id, slot)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordNotebookScheduleRun saves the run a schedule started, or why it
// did not start.
func (s *Store) RecordNotebookScheduleRun(ctx context.Context, id, runID, runErr string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_schedules")+" SET last_run_id = ?, last_run_at = ?, last_error = ? WHERE id = ?", runID, now(), runErr, id)
	return err
}
