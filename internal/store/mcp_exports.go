package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// mcpExportStale is how long a running export may go without a heartbeat
// before it counts as cut off, as by a crash of the server writing it.
const mcpExportStale = 2 * time.Minute

// MCPExport is an export an MCP agent reads back in pieces through the MCP
// connection. Its file is kept in chunks of ChunkSize bytes until it
// expires.
type MCPExport struct {
	ID           string
	UserID       string
	TokenID      string
	ConnectionID string
	Filename     string
	Format       string
	Bytes        int64
	Rows         int64
	Truncated    bool
	ChunkSize    int
	Complete     bool
	// Error is why the export failed; a failed export keeps no file.
	Error     string
	CreatedAt int64
	ExpiresAt int64
	// HeartbeatAt is when the export was last known to be running.
	HeartbeatAt int64
}

// Interrupted reports an export that stopped before its file was whole.
func (e *MCPExport) Interrupted() bool {
	return !e.Complete && e.HeartbeatAt > 0 && e.HeartbeatAt < now()-mcpExportStale.Milliseconds()
}

func (s *Store) CreateMCPExport(ctx context.Context, e *MCPExport) error {
	if e.ID == "" {
		e.ID = NewID()
	}

	e.CreatedAt = now()
	e.HeartbeatAt = e.CreatedAt

	_, err := s.exec(ctx, "INSERT INTO "+s.t("mcp_exports")+
		" (id, user_id, token_id, connection_id, filename, format, chunk_size, created_at, expires_at, heartbeat_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		e.ID, e.UserID, e.TokenID, e.ConnectionID, e.Filename, e.Format, e.ChunkSize, e.CreatedAt, e.ExpiresAt, e.HeartbeatAt)

	return err
}

// AddMCPExportChunk stores one chunk of an export's file, base64 encoded.
func (s *Store) AddMCPExportChunk(ctx context.Context, id string, seq int, data string) error {
	_, err := s.exec(ctx, "INSERT INTO "+s.t("mcp_export_chunks")+" (export_id, seq, data) VALUES (?, ?, ?)", id, seq, data)

	return err
}

// HeartbeatMCPExport says an export is still being written; false when it is
// gone, as with its user or connection.
func (s *Store) HeartbeatMCPExport(ctx context.Context, id string) (bool, error) {
	res, err := s.exec(ctx, "UPDATE "+s.t("mcp_exports")+" SET heartbeat_at = ? WHERE id = ?", now(), id)
	if err != nil {
		return false, err
	}

	n, err := res.RowsAffected()

	return n > 0, err
}

// FinishMCPExport marks an export's file complete.
func (s *Store) FinishMCPExport(ctx context.Context, id string, bytes, rows int64, truncated bool) error {
	_, err := s.exec(ctx, "UPDATE "+s.t("mcp_exports")+" SET bytes = ?, row_count = ?, truncated = ?, complete = 1 WHERE id = ?",
		bytes, rows, b2i(truncated), id)

	return err
}

// GetMCPExport returns an export of the user that has not expired.
func (s *Store) GetMCPExport(ctx context.Context, userID, id string) (*MCPExport, error) {
	var (
		e                   MCPExport
		truncated, complete int
	)

	err := s.queryRow(ctx, "SELECT id, user_id, token_id, connection_id, filename, format, bytes, row_count, truncated, chunk_size, complete, error, created_at, expires_at, heartbeat_at FROM "+
		s.t("mcp_exports")+" WHERE id = ? AND user_id = ?", id, userID).
		Scan(&e.ID, &e.UserID, &e.TokenID, &e.ConnectionID, &e.Filename, &e.Format, &e.Bytes, &e.Rows, &truncated, &e.ChunkSize, &complete, &e.Error, &e.CreatedAt, &e.ExpiresAt, &e.HeartbeatAt)
	e.Truncated, e.Complete = truncated != 0, complete != 0
	if errors.Is(err, sql.ErrNoRows) || err == nil && e.ExpiresAt < now() {
		return nil, ErrNotFound
	}

	if err != nil {
		return nil, err
	}

	return &e, nil
}

// MCPExportChunks returns the chunks from seq on, at most limit of them.
func (s *Store) MCPExportChunks(ctx context.Context, id string, seq, limit int) ([]string, error) {
	rows, err := s.query(ctx, "SELECT data FROM "+s.t("mcp_export_chunks")+" WHERE export_id = ? AND seq >= ? ORDER BY seq LIMIT ?", id, seq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var out []string

	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}

		out = append(out, d)
	}

	return out, rows.Err()
}

// LastMCPExportChunk returns the last chunk stored so far, or ErrNotFound.
func (s *Store) LastMCPExportChunk(ctx context.Context, id string) (int, string, error) {
	var (
		seq  int
		data string
	)

	err := s.queryRow(ctx, "SELECT seq, data FROM "+s.t("mcp_export_chunks")+" WHERE export_id = ? ORDER BY seq DESC LIMIT 1", id).Scan(&seq, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", ErrNotFound
	}

	return seq, data, err
}

// FailMCPExport keeps why an export failed and drops what it wrote.
func (s *Store) FailMCPExport(ctx context.Context, id, msg string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_export_chunks")+" WHERE export_id = ?"), id); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, s.q("UPDATE "+s.t("mcp_exports")+" SET error = ?, complete = 1 WHERE id = ?"), msg, id)

		return err
	})
}

func (s *Store) DeleteMCPExport(ctx context.Context, id string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_export_chunks")+" WHERE export_id = ?"), id); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_exports")+" WHERE id = ?"), id)

		return err
	})
}

// DeleteExpiredMCPExports drops expired exports with their chunks.
func (s *Store) DeleteExpiredMCPExports(ctx context.Context) (int64, error) {
	var n int64

	err := s.inTx(ctx, func(tx *sql.Tx) error {
		t := now()

		if _, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_export_chunks")+" WHERE export_id IN (SELECT id FROM "+s.t("mcp_exports")+" WHERE expires_at < ?)"), t); err != nil {
			return err
		}

		res, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_exports")+" WHERE expires_at < ?"), t)
		if err != nil {
			return err
		}

		n, _ = res.RowsAffected()

		return nil
	})

	return n, err
}
