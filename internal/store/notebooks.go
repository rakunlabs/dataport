package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/rakunlabs/dataport/internal/notebook"
)

type Notebook struct {
	ID               string             `json:"id"`
	OwnerID          string             `json:"owner_id"`
	Name             string             `json:"name"`
	Path             string             `json:"path"`
	Document         notebook.Document  `json:"document"`
	Published        *notebook.Document `json:"-"`
	Version          int                `json:"version"`
	PublishedVersion int                `json:"published_version"`
	CreatedAt        int64              `json:"created_at"`
	UpdatedAt        int64              `json:"updated_at"`
	Permission       string             `json:"permission"`
	// Set in listings: the owner's username.
	OwnerName string `json:"owner_name,omitempty"`
}

// SubjectEveryone shares a notebook with every user who may use notebooks;
// its subject id is empty.
const SubjectEveryone = "everyone"

type NotebookAccess struct {
	SubjectType string `json:"subject_type"`
	SubjectID   string `json:"subject_id"`
	Permission  string `json:"permission"`
}

const notebookColumns = "id, owner_id, name, path, document, published, version, published_version, created_at, updated_at"

var ErrVersion = errors.New("notebook changed; reload before saving")

func scanNotebook(row interface{ Scan(...any) error }) (*Notebook, error) {
	var n Notebook
	var doc, pub string
	if err := row.Scan(&n.ID, &n.OwnerID, &n.Name, &n.Path, &doc, &pub, &n.Version, &n.PublishedVersion, &n.CreatedAt, &n.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := json.Unmarshal([]byte(doc), &n.Document); err != nil {
		return nil, err
	}
	n.Document.Normalize()
	if pub != "" {
		if err := json.Unmarshal([]byte(pub), &n.Published); err != nil {
			return nil, err
		}
		if n.Published != nil {
			n.Published.Normalize()
		}
	}
	return &n, nil
}

// NotebookAccessSetting holds who may use notebooks and whether they may
// keep notebooks private; see NotebooksShared.
const NotebookAccessSetting = "notebook_access"

// NotebooksShared reports whether every notebook is open to every user who
// may use notebooks, to view, run and edit, whatever its sharing list says.
// It is the default; an admin can allow private notebooks instead. It is
// read on every use, so every replica applies a change at once.
func (s *Store) NotebooksShared(ctx context.Context) (bool, error) {
	raw, err := s.GetSetting(ctx, NotebookAccessSetting)
	if errors.Is(err, ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var v struct {
		AllowPrivate bool `json:"allow_private"`
	}
	if json.Unmarshal([]byte(raw), &v) != nil {
		return true, nil
	}
	return !v.AllowPrivate, nil
}

func (s *Store) NotebookPermission(ctx context.Context, u *User, n *Notebook) (string, error) {
	if u.IsAdmin() || n.OwnerID == u.ID {
		return "owner", nil
	}
	shared, err := s.NotebooksShared(ctx)
	if err != nil {
		return "", err
	}
	return s.notebookPermission(ctx, u, n, shared)
}

func (s *Store) notebookPermission(ctx context.Context, u *User, n *Notebook, shared bool) (string, error) {
	if u.IsAdmin() || n.OwnerID == u.ID {
		return "owner", nil
	}
	if shared {
		return "edit", nil
	}
	rows, err := s.query(ctx, "SELECT permission FROM "+s.t("notebook_access")+" WHERE notebook_id = ? AND (subject_type = 'everyone' OR (subject_type = 'user' AND subject_id = ?) OR (subject_type = 'group' AND subject_id IN (SELECT group_id FROM "+s.t("group_members")+" WHERE user_id = ?)))", n.ID, u.ID, u.ID)
	if err != nil {
		return "", err
	}
	defer rows.Close() //nolint:errcheck
	permission := ""
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return "", err
		}
		permission = strongerPermission(permission, p)
	}
	return permission, rows.Err()
}

func (s *Store) GetNotebook(ctx context.Context, u *User, id string, byPath bool) (*Notebook, error) {
	field := "id"
	if byPath {
		field = "path"
	}
	n, err := scanNotebook(s.queryRow(ctx, "SELECT "+notebookColumns+" FROM "+s.t("notebooks")+" WHERE "+field+" = ?", id))
	if err != nil {
		return nil, err
	}
	n.Permission, err = s.NotebookPermission(ctx, u, n)
	if err != nil {
		return nil, err
	}
	if n.Permission == "" {
		return nil, ErrNotFound
	}
	return n, nil
}

func (s *Store) ListNotebooks(ctx context.Context, u *User) ([]*Notebook, error) {
	q := "SELECT " + notebookColumns + " FROM " + s.t("notebooks") + " n"
	var args []any
	shared, err := s.NotebooksShared(ctx)
	if err != nil {
		return nil, err
	}
	if !u.IsAdmin() && !shared {
		q += " WHERE owner_id = ? OR EXISTS (SELECT 1 FROM " + s.t("notebook_access") + " a WHERE a.notebook_id = n.id AND (a.subject_type = 'everyone' OR (a.subject_type = 'user' AND a.subject_id = ?) OR (a.subject_type = 'group' AND a.subject_id IN (SELECT group_id FROM " + s.t("group_members") + " WHERE user_id = ?))))"
		args = []any{u.ID, u.ID, u.ID}
	}
	rows, err := s.query(ctx, q+" ORDER BY updated_at DESC LIMIT 500", args...)
	if err != nil {
		return nil, err
	}
	list := []*Notebook{}
	for rows.Next() {
		n, err := scanNotebook(rows)
		if err != nil {
			rows.Close() //nolint:errcheck
			return nil, err
		}
		list = append(list, n)
	}
	err = rows.Err()
	rows.Close() //nolint:errcheck
	if err != nil {
		return nil, err
	}
	owners := map[string]string{}
	// The user's access to every notebook, read once rather than per row.
	var access map[string]string
	if !u.IsAdmin() && !shared {
		if access, err = s.notebookAccessOf(ctx, u); err != nil {
			return nil, err
		}
	}
	for _, n := range list {
		if _, ok := owners[n.OwnerID]; !ok {
			if o, err := s.GetUser(ctx, n.OwnerID); err == nil {
				owners[n.OwnerID] = o.Username
			} else {
				owners[n.OwnerID] = ""
			}
		}
		n.OwnerName = owners[n.OwnerID]
		switch {
		case u.IsAdmin() || n.OwnerID == u.ID:
			n.Permission = "owner"
		case shared:
			n.Permission = "edit"
		default:
			n.Permission = access[n.ID]
		}
		// The listing carries metadata only, never SQL or published content.
		n.Document = notebook.Document{}
		n.Published = nil
	}
	return list, nil
}

// notebookAccessOf gives the user's strongest permission on each notebook
// shared with them, by notebook id.
func (s *Store) notebookAccessOf(ctx context.Context, u *User) (map[string]string, error) {
	rows, err := s.query(ctx, "SELECT notebook_id, permission FROM "+s.t("notebook_access")+" WHERE subject_type = 'everyone' OR (subject_type = 'user' AND subject_id = ?) OR (subject_type = 'group' AND subject_id IN (SELECT group_id FROM "+s.t("group_members")+" WHERE user_id = ?))", u.ID, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := map[string]string{}
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, err
		}
		out[id] = strongerPermission(out[id], p)
	}
	return out, rows.Err()
}

// strongerPermission keeps the stronger of two shared permissions:
// edit, then run, then view.
func strongerPermission(have, p string) string {
	if p == "edit" || have == "" || p == "run" && have == "view" {
		return p
	}
	return have
}

func (s *Store) SaveNotebook(ctx context.Context, n *Notebook) error {
	n.Document.Normalize()
	doc, err := json.Marshal(n.Document)
	if err != nil {
		return err
	}
	n.UpdatedAt = now()
	if n.ID == "" {
		n.ID = NewID()
		n.Version = 1
		n.CreatedAt = n.UpdatedAt
		_, err := s.exec(ctx, "INSERT INTO "+s.t("notebooks")+" ("+notebookColumns+") VALUES (?, ?, ?, ?, ?, '', 1, 0, ?, ?)", n.ID, n.OwnerID, n.Name, n.Path, string(doc), n.CreatedAt, n.UpdatedAt)
		return wrapWriteErr(err)
	}
	res, err := s.exec(ctx, "UPDATE "+s.t("notebooks")+" SET name = ?, path = ?, document = ?, version = version + 1, updated_at = ? WHERE id = ? AND version = ?", n.Name, n.Path, string(doc), n.UpdatedAt, n.ID, n.Version)
	if err != nil {
		return wrapWriteErr(err)
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrVersion
	}
	n.Version++
	return nil
}

func (s *Store) PublishNotebook(ctx context.Context, id string, version int, publish bool) error {
	q := "UPDATE " + s.t("notebooks") + " SET published = document, published_version = version WHERE id = ? AND version = ?"
	if !publish {
		q = "UPDATE " + s.t("notebooks") + " SET published = '', published_version = 0 WHERE id = ? AND version = ?"
	}
	res, err := s.exec(ctx, q, id, version)
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return ErrVersion
	}
	return nil
}

func (s *Store) DeleteNotebook(ctx context.Context, id string) error {
	_, err := s.exec(ctx, "DELETE FROM "+s.t("notebooks")+" WHERE id = ?", id)
	return err
}

func (s *Store) NotebookAccess(ctx context.Context, id string) ([]NotebookAccess, error) {
	rows, err := s.query(ctx, "SELECT subject_type, subject_id, permission FROM "+s.t("notebook_access")+" WHERE notebook_id = ? ORDER BY subject_type, subject_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := []NotebookAccess{}
	for rows.Next() {
		var a NotebookAccess
		if err := rows.Scan(&a.SubjectType, &a.SubjectID, &a.Permission); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) SetNotebookAccess(ctx context.Context, id string, access []NotebookAccess) error {
	return wrapWriteErr(s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("notebook_access")+" WHERE notebook_id = ?"), id); err != nil {
			return err
		}
		for _, a := range access {
			if _, err := tx.ExecContext(ctx, s.q("INSERT INTO "+s.t("notebook_access")+" (notebook_id, subject_type, subject_id, permission) VALUES (?, ?, ?, ?)"), id, a.SubjectType, a.SubjectID, a.Permission); err != nil {
				return err
			}
		}
		return nil
	}))
}

// NotebookRun stores metadata only. Result rows and request parameters are not
// retained in the history; a background caller retrieves status, not raw data.
type NotebookRun struct {
	ID              string          `json:"id"`
	NotebookID      string          `json:"notebook_id"`
	UserID          string          `json:"user_id"`
	Version         int             `json:"version"`
	Status          string          `json:"status"`
	Source          string          `json:"source"`
	Info            json.RawMessage `json:"info"`
	CancelRequested bool            `json:"cancel_requested"`
	CreatedAt       int64           `json:"created_at"`
	UpdatedAt       int64           `json:"updated_at"`
	// Set in the list of every run: the notebook and who ran it.
	NotebookName string `json:"notebook_name,omitempty"`
	NotebookPath string `json:"notebook_path,omitempty"`
	Username     string `json:"username,omitempty"`
}

// NotebookRunFilter narrows the list of every notebook run.
type NotebookRunFilter struct {
	// UserID keeps the runs of one user; empty keeps everyone's.
	UserID     string
	NotebookID string
	Status     string
	Source     string
	// Search matches the notebook's name or path.
	Search string
	// Username keeps runs of users whose name contains it.
	Username string
	// From and To keep runs started in [From, To), in Unix milliseconds;
	// zero leaves that side open.
	From   int64
	To     int64
	Limit  int
	Offset int
}

// ListAllNotebookRuns lists runs across notebooks, newest first, with the
// notebook's name and path and the username of who ran each.
func (s *Store) ListAllNotebookRuns(ctx context.Context, f NotebookRunFilter) ([]*NotebookRun, error) {
	cols := ""
	for i, c := range strings.Split(notebookRunColumns, ", ") {
		if i > 0 {
			cols += ", "
		}
		cols += "r." + c
	}
	q := "SELECT " + cols + ", n.name, n.path, COALESCE(u.username, '') FROM " + s.t("notebook_runs") + " r JOIN " + s.t("notebooks") + " n ON n.id = r.notebook_id LEFT JOIN " + s.t("users") + " u ON u.id = r.user_id WHERE 1 = 1"
	var args []any
	if f.UserID != "" {
		q += " AND r.user_id = ?"
		args = append(args, f.UserID)
	}
	if f.NotebookID != "" {
		q += " AND r.notebook_id = ?"
		args = append(args, f.NotebookID)
	}
	if f.Status != "" {
		q += " AND r.status = ?"
		args = append(args, f.Status)
	}
	if f.Source != "" {
		q += " AND r.source = ?"
		args = append(args, f.Source)
	}
	if f.Search != "" {
		like := "%" + strings.ToLower(f.Search) + "%"
		q += " AND (LOWER(n.name) LIKE ? OR LOWER(n.path) LIKE ?)"
		args = append(args, like, like)
	}
	if f.Username != "" {
		q += " AND LOWER(COALESCE(u.username, '')) LIKE ?"
		args = append(args, "%"+strings.ToLower(f.Username)+"%")
	}
	if f.From > 0 {
		q += " AND r.created_at >= ?"
		args = append(args, f.From)
	}
	if f.To > 0 {
		q += " AND r.created_at < ?"
		args = append(args, f.To)
	}
	q += " ORDER BY r.created_at DESC LIMIT ? OFFSET ?"
	args = append(args, f.Limit, f.Offset)
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := []*NotebookRun{}
	for rows.Next() {
		var run NotebookRun
		var info string
		var cancel int
		if err := rows.Scan(&run.ID, &run.NotebookID, &run.UserID, &run.Version, &run.Status, &run.Source, &info, &cancel, &run.CreatedAt, &run.UpdatedAt, &run.NotebookName, &run.NotebookPath, &run.Username); err != nil {
			return nil, err
		}
		run.Info = json.RawMessage(info)
		run.CancelRequested = cancel != 0
		out = append(out, &run)
	}
	return out, rows.Err()
}

func (s *Store) CreateNotebookRun(ctx context.Context, run *NotebookRun) error {
	run.ID = NewID()
	run.CreatedAt = now()
	run.UpdatedAt = run.CreatedAt
	run.Status = "running"
	_, err := s.exec(ctx, "INSERT INTO "+s.t("notebook_runs")+" (id, notebook_id, user_id, version, status, source, info, created_at, updated_at) VALUES (?, ?, ?, ?, 'running', ?, '{}', ?, ?)", run.ID, run.NotebookID, run.UserID, run.Version, run.Source, run.CreatedAt, run.UpdatedAt)
	return err
}

func scanNotebookRun(row interface{ Scan(...any) error }) (*NotebookRun, error) {
	var run NotebookRun
	var info string
	var cancel int
	if err := row.Scan(&run.ID, &run.NotebookID, &run.UserID, &run.Version, &run.Status, &run.Source, &info, &cancel, &run.CreatedAt, &run.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	run.Info = json.RawMessage(info)
	run.CancelRequested = cancel != 0
	return &run, nil
}

const notebookRunColumns = "id, notebook_id, user_id, version, status, source, info, cancel_requested, created_at, updated_at"

func (s *Store) GetNotebookRun(ctx context.Context, id string) (*NotebookRun, error) {
	return scanNotebookRun(s.queryRow(ctx, "SELECT "+notebookRunColumns+" FROM "+s.t("notebook_runs")+" WHERE id = ?", id))
}

func (s *Store) ListNotebookRuns(ctx context.Context, notebookID, userID string, limit, offset int) ([]*NotebookRun, error) {
	q := "SELECT " + notebookRunColumns + " FROM " + s.t("notebook_runs") + " WHERE notebook_id = ?"
	args := []any{notebookID}
	if userID != "" {
		q += " AND user_id = ?"
		args = append(args, userID)
	}
	q += " ORDER BY created_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)
	rows, err := s.query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck
	out := []*NotebookRun{}
	for rows.Next() {
		run, err := scanNotebookRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

func (s *Store) UpdateNotebookRun(ctx context.Context, id, status string, info any) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET status = ?, info = ?, updated_at = ? WHERE id = ? AND status = 'running'", status, string(b), now(), id)
	return err
}

// HeartbeatNotebookRun uses a fenced predicate: an expired worker must stop,
// and cannot overwrite a terminal state published by another instance.
func (s *Store) HeartbeatNotebookRun(ctx context.Context, id string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET updated_at = ? WHERE id = ? AND status = 'running' AND cancel_requested = 0", now(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// AskNotebookRun saves a question a running program waits for; an empty key
// takes it away.
func (s *Store) AskNotebookRun(ctx context.Context, id, key, question string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET ask_key = ?, ask = ?, answer = '' WHERE id = ?", key, question, id)
	return err
}

// NotebookRunQuestion gives the latest question a run of the user waits
// for, or ErrNotFound.
func (s *Store) NotebookRunQuestion(ctx context.Context, notebookID, userID string) (string, error) {
	var question string
	err := s.queryRow(ctx, "SELECT ask FROM "+s.t("notebook_runs")+" WHERE notebook_id = ? AND user_id = ? AND status = 'running' AND ask_key <> '' AND answer = '' ORDER BY created_at DESC LIMIT 1", notebookID, userID).Scan(&question)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return question, err
}

// AnswerNotebookRun answers a question once; false when it is not asked.
func (s *Store) AnswerNotebookRun(ctx context.Context, id, key, answer string) (bool, error) {
	if key == "" {
		return false, nil
	}
	res, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET answer = ? WHERE id = ? AND ask_key = ? AND answer = '' AND status = 'running'", answer, id, key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) NotebookRunAnswer(ctx context.Context, id, key string) (string, error) {
	var answer string
	err := s.queryRow(ctx, "SELECT answer FROM "+s.t("notebook_runs")+" WHERE id = ? AND ask_key = ?", id, key).Scan(&answer)
	return answer, err
}

// RunLost is the error of a run whose server stopped reporting it.
const RunLost = "worker heartbeat expired"

// SetNotebookRunErrors keeps the sealed errors of a run.
func (s *Store) SetNotebookRunErrors(ctx context.Context, id, sealed string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET errors = ? WHERE id = ?", sealed, id)
	return err
}

func (s *Store) NotebookRunErrors(ctx context.Context, id string) (string, error) {
	var sealed string
	err := s.queryRow(ctx, "SELECT errors FROM "+s.t("notebook_runs")+" WHERE id = ?", id).Scan(&sealed)
	return sealed, err
}

// SetNotebookRunOutput keeps what the programs of a run printed, sealed.
func (s *Store) SetNotebookRunOutput(ctx context.Context, id, sealed string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET output = ? WHERE id = ?", sealed, id)
	return err
}

func (s *Store) NotebookRunOutput(ctx context.Context, id string) (string, error) {
	var sealed string
	err := s.queryRow(ctx, "SELECT output FROM "+s.t("notebook_runs")+" WHERE id = ?", id).Scan(&sealed)
	return sealed, err
}

// NotebookState gives the sealed state of a notebook and its version, which
// is 0 while nothing was saved.
func (s *Store) NotebookState(ctx context.Context, notebookID string) (sealed string, version, updatedAt int64, err error) {
	err = s.queryRow(ctx, "SELECT value_enc, version, updated_at FROM "+s.t("notebook_state")+" WHERE notebook_id = ?", notebookID).Scan(&sealed, &version, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, nil
	}
	return sealed, version, updatedAt, err
}

// SetNotebookState replaces the state read at version. It reports false when
// another one was saved since.
func (s *Store) SetNotebookState(ctx context.Context, notebookID, sealed string, version int64) (bool, error) {
	var res sql.Result
	var err error
	if version == 0 {
		res, err = s.exec(ctx, "INSERT INTO "+s.t("notebook_state")+" (notebook_id, value_enc, version, updated_at) VALUES (?, ?, 1, ?) ON CONFLICT (notebook_id) DO NOTHING", notebookID, sealed, now())
	} else {
		res, err = s.exec(ctx, "UPDATE "+s.t("notebook_state")+" SET value_enc = ?, version = version + 1, updated_at = ? WHERE notebook_id = ? AND version = ?", sealed, now(), notebookID, version)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) CancelNotebookRun(ctx context.Context, id string) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET cancel_requested = 1 WHERE id = ? AND status = 'running'", id)
	return err
}

func (s *Store) MaintainNotebookRuns(ctx context.Context, staleBefore, deleteBefore int64) error {
	if _, err := s.exec(ctx, "UPDATE "+s.t("notebook_runs")+" SET status = 'failed', info = ?, updated_at = ?, ask_key = '', ask = '' WHERE status = 'running' AND updated_at < ?", `{"error":"`+RunLost+`"}`, now(), staleBefore); err != nil {
		return err
	}
	_, err := s.exec(ctx, "DELETE FROM "+s.t("notebook_runs")+" WHERE status <> 'running' AND created_at < ?", deleteBefore)
	return err
}
