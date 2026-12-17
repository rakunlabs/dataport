package store

import (
	"context"
	"database/sql"
	"errors"
)

// MCPDownload is a link an MCP agent fetches an export through.
type MCPDownload struct {
	KeyHash      string
	UserID       string
	TokenID      string
	ConnectionID string
	// Request is the export to run, as JSON.
	Request   string
	CreatedAt int64
	ExpiresAt int64
}

func (s *Store) CreateMCPDownload(ctx context.Context, d *MCPDownload) error {
	d.CreatedAt = now()

	_, err := s.exec(ctx, "INSERT INTO "+s.t("mcp_downloads")+
		" (key_hash, user_id, token_id, connection_id, request, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		d.KeyHash, d.UserID, d.TokenID, d.ConnectionID, d.Request, d.CreatedAt, d.ExpiresAt)

	return err
}

// TakeMCPDownload returns a download link and deletes it, so it opens once,
// also across replicas. An expired or used link is ErrNotFound.
func (s *Store) TakeMCPDownload(ctx context.Context, hash string) (*MCPDownload, error) {
	var d MCPDownload

	err := s.inTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, s.q("SELECT key_hash, user_id, token_id, connection_id, request, created_at, expires_at FROM "+
			s.t("mcp_downloads")+" WHERE key_hash = ?"), hash).
			Scan(&d.KeyHash, &d.UserID, &d.TokenID, &d.ConnectionID, &d.Request, &d.CreatedAt, &d.ExpiresAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}

			return err
		}

		res, err := tx.ExecContext(ctx, s.q("DELETE FROM "+s.t("mcp_downloads")+" WHERE key_hash = ?"), hash)
		if err != nil {
			return err
		}

		// Another request took it first.
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if d.ExpiresAt < now() {
		return nil, ErrNotFound
	}

	return &d, nil
}

func (s *Store) DeleteExpiredMCPDownloads(ctx context.Context) (int64, error) {
	res, err := s.exec(ctx, "DELETE FROM "+s.t("mcp_downloads")+" WHERE expires_at < ?", now())
	if err != nil {
		return 0, err
	}

	return res.RowsAffected()
}
