package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

type QueryLog struct {
	ID             string `json:"id"`
	UserID         string `json:"user_id"`
	Username       string `json:"username"`
	ConnectionID   string `json:"connection_id"`
	ConnectionName string `json:"connection_name"`
	Database       string `json:"database"`
	SQL            string `json:"sql"`
	Status         string `json:"status"`
	Error          string `json:"error"`
	RowCount       int64  `json:"row_count"`
	DurationMS     int64  `json:"duration_ms"`
	// Source is where the statement came from: "web" or "mcp".
	Source    string `json:"source"`
	CreatedAt int64  `json:"created_at"`
}

const maxLoggedSQL = 64 * 1024

func (s *Store) AddQueryLog(ctx context.Context, l *QueryLog) error {
	l.ID = NewID()
	if l.CreatedAt == 0 {
		l.CreatedAt = now()
	}

	if l.Source == "" {
		l.Source = "web"
	}

	if len(l.SQL) > maxLoggedSQL {
		// A cut inside a character is invalid UTF-8, which PostgreSQL refuses.
		l.SQL = strings.ToValidUTF8(l.SQL[:maxLoggedSQL], "")
	}

	_, err := s.exec(ctx, "INSERT INTO "+s.t("query_log")+
		" (id, user_id, username, connection_id, connection_name, database_name, sql_text, status, error, row_count, duration_ms, source, created_at)"+
		" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		l.ID, l.UserID, l.Username, l.ConnectionID, l.ConnectionName, l.Database, l.SQL, l.Status, l.Error,
		l.RowCount, l.DurationMS, l.Source, l.CreatedAt)

	return err
}

type QueryLogFilter struct {
	UserID       string
	ConnectionID string
	Search       string
	Source       string
	// Status keeps entries of one outcome; "error" also takes "unreachable".
	Status string
	Before int64
	// BeforeID, with Before, continues after the entry with that id and
	// time, so entries of the same millisecond are not skipped between
	// pages. Without it every entry of the Before millisecond is skipped.
	BeforeID string
	// From and To keep entries made in [From, To), in Unix milliseconds;
	// zero leaves that side open.
	From  int64
	To    int64
	Limit int
	// Offset skips that many entries, for numbered pages.
	Offset int
}

func (f QueryLogFilter) where() (string, []any) {
	var (
		where []string
		args  []any
	)

	if f.UserID != "" {
		where = append(where, "user_id = ?")
		args = append(args, f.UserID)
	}

	if f.ConnectionID != "" {
		where = append(where, "connection_id = ?")
		args = append(args, f.ConnectionID)
	}

	if f.Search != "" {
		where = append(where, "LOWER(sql_text) LIKE ?")
		args = append(args, "%"+strings.ToLower(f.Search)+"%")
	}

	if f.Source != "" {
		where = append(where, "source = ?")
		args = append(args, f.Source)
	}

	switch f.Status {
	case "":
	case "error":
		where = append(where, "status IN (?, ?)")
		args = append(args, "error", "unreachable")
	default:
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}

	switch {
	case f.Before > 0 && f.BeforeID != "":
		where = append(where, "(created_at < ? OR (created_at = ? AND id < ?))")
		args = append(args, f.Before, f.Before, f.BeforeID)
	case f.Before > 0:
		where = append(where, "created_at < ?")
		args = append(args, f.Before)
	}

	if f.From > 0 {
		where = append(where, "created_at >= ?")
		args = append(args, f.From)
	}

	if f.To > 0 {
		where = append(where, "created_at < ?")
		args = append(args, f.To)
	}

	if len(where) == 0 {
		return "", args
	}

	return " WHERE " + strings.Join(where, " AND "), args
}

func (s *Store) ListQueryLog(ctx context.Context, f QueryLogFilter) ([]*QueryLog, error) {
	where, args := f.where()

	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}

	query := "SELECT id, user_id, username, connection_id, connection_name, database_name, sql_text, status, error, row_count, duration_ms, source, created_at FROM " +
		s.t("query_log") + where + " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, f.Limit)

	if f.Offset > 0 {
		query += " OFFSET ?"
		args = append(args, f.Offset)
	}

	rows, err := s.query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []*QueryLog{}

	for rows.Next() {
		var l QueryLog
		if err := rows.Scan(&l.ID, &l.UserID, &l.Username, &l.ConnectionID, &l.ConnectionName, &l.Database, &l.SQL,
			&l.Status, &l.Error, &l.RowCount, &l.DurationMS, &l.Source, &l.CreatedAt); err != nil {
			return nil, err
		}

		list = append(list, &l)
	}

	return list, rows.Err()
}

// CountQueryLog counts the entries the filter keeps, ignoring its paging.
func (s *Store) CountQueryLog(ctx context.Context, f QueryLogFilter) (int64, error) {
	f.Before, f.BeforeID = 0, ""
	where, args := f.where()

	var n int64
	err := s.queryRow(ctx, "SELECT COUNT(*) FROM "+s.t("query_log")+where, args...).Scan(&n)

	return n, err
}

// ////////////////////////////////////////////
// Saved queries

type SavedQuery struct {
	ID           string `json:"id"`
	UserID       string `json:"-"`
	ConnectionID string `json:"connection_id"`
	Name         string `json:"name"`
	SQL          string `json:"sql"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

func (s *Store) ListSavedQueries(ctx context.Context, userID string) ([]*SavedQuery, error) {
	rows, err := s.query(ctx, "SELECT id, user_id, connection_id, name, sql_text, created_at, updated_at FROM "+
		s.t("saved_queries")+" WHERE user_id = ? ORDER BY name", userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	list := []*SavedQuery{}

	for rows.Next() {
		var q SavedQuery
		if err := rows.Scan(&q.ID, &q.UserID, &q.ConnectionID, &q.Name, &q.SQL, &q.CreatedAt, &q.UpdatedAt); err != nil {
			return nil, err
		}

		list = append(list, &q)
	}

	return list, rows.Err()
}

func (s *Store) GetSavedQuery(ctx context.Context, userID, id string) (*SavedQuery, error) {
	var q SavedQuery

	err := s.queryRow(ctx, "SELECT id, user_id, connection_id, name, sql_text, created_at, updated_at FROM "+
		s.t("saved_queries")+" WHERE id = ? AND user_id = ?", id, userID).
		Scan(&q.ID, &q.UserID, &q.ConnectionID, &q.Name, &q.SQL, &q.CreatedAt, &q.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	return &q, err
}

func (s *Store) CreateSavedQuery(ctx context.Context, q *SavedQuery) error {
	ts := now()
	q.ID = NewID()
	q.CreatedAt, q.UpdatedAt = ts, ts

	_, err := s.exec(ctx, "INSERT INTO "+s.t("saved_queries")+
		" (id, user_id, connection_id, name, sql_text, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		q.ID, q.UserID, q.ConnectionID, q.Name, q.SQL, ts, ts)

	return err
}

func (s *Store) UpdateSavedQuery(ctx context.Context, q *SavedQuery) error {
	q.UpdatedAt = now()

	res, err := s.exec(ctx, "UPDATE "+s.t("saved_queries")+
		" SET connection_id = ?, name = ?, sql_text = ?, updated_at = ? WHERE id = ? AND user_id = ?",
		q.ConnectionID, q.Name, q.SQL, q.UpdatedAt, q.ID, q.UserID)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}

	return nil
}

func (s *Store) DeleteSavedQuery(ctx context.Context, userID, id string) error {
	res, err := s.exec(ctx, "DELETE FROM "+s.t("saved_queries")+" WHERE id = ? AND user_id = ?", id, userID)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}

	return nil
}
