package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// A result cut at the row or byte limit carries a next_cursor. Passing it
// back with the same call runs the statement again and returns the rows
// after those already returned. Nothing is kept between calls, so any
// replica serves the next page; the cursor is sealed with the secret key and
// bound to the user, the connection or notebook cell and the exact SQL.

// mcpCursorTTL is how long a cursor stays usable.
const mcpCursorTTL = 6 * time.Hour

// mcpMaxCellChars caps the max_cell_chars a caller may ask for.
const mcpMaxCellChars = 1_000_000

type mcpCursor struct {
	// Kind is "query" or "notebook".
	Kind       string `json:"k"`
	User       string `json:"u"`
	Connection string `json:"c,omitempty"`
	Notebook   string `json:"n,omitempty"`
	Cell       string `json:"p,omitempty"`
	// Hash binds the SQL, or the notebook version and inputs.
	Hash    string `json:"h"`
	Offset  int    `json:"o"`
	Expires int64  `json:"e"`
}

func (s *Server) sealCursor(c mcpCursor) (string, error) {
	c.Expires = time.Now().Add(mcpCursorTTL).UnixMilli()

	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}

	sealed, err := s.cipher.Encrypt(string(raw))
	if err != nil {
		return "", err
	}

	return base64.RawURLEncoding.EncodeToString([]byte(sealed)), nil
}

// readCursor opens a cursor of this instance and user that has not expired.
func (s *Server) readCursor(token, kind, user string) (mcpCursor, error) {
	var c mcpCursor

	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil {
		return c, errors.New("cursor is not valid; run the call again without it")
	}

	plain, err := s.cipher.Decrypt(string(sealed))
	if err != nil || json.Unmarshal([]byte(plain), &c) != nil {
		return c, errors.New("cursor is not valid on this dataport instance; it was made by another one, or the secret key changed")
	}

	switch {
	case time.Now().UnixMilli() > c.Expires:
		return c, errors.New("cursor expired; run the call again without it")
	case c.Kind != kind || c.User != user:
		return c, errors.New("cursor belongs to another tool or user")
	case c.Offset < 0:
		return c, errors.New("cursor is not valid; run the call again without it")
	}

	return c, nil
}

// openCursor reads a cursor and checks it belongs to this call.
func (s *Server) openCursor(token string, want mcpCursor) (mcpCursor, error) {
	c, err := s.readCursor(token, want.Kind, want.User)
	if err != nil {
		return c, err
	}

	switch {
	case c.Connection != want.Connection || c.Notebook != want.Notebook || c.Cell != want.Cell:
		return c, errors.New("cursor belongs to another call; pass it with the same connection, notebook and cell")
	case c.Hash != want.Hash:
		return c, errors.New("cursor belongs to other SQL or inputs; pass it with exactly the same call")
	}

	return c, nil
}

func hashOf(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}

	return hex.EncodeToString(h.Sum(nil)[:16])
}

// mcpShape is how one call wants its rows: the cell length and the size of
// all rows together.
type mcpShape struct {
	cellChars int
	maxBytes  int
}

// shape resolves max_cell_chars and max_bytes: 0 keeps the server's cell
// length and no byte cap, -1 asks for whole cells.
func (s *Server) shape(cellChars, maxBytes int) (mcpShape, error) {
	switch {
	case cellChars < -1 || cellChars > mcpMaxCellChars:
		return mcpShape{}, errors.New("max_cell_chars must be -1 (whole values), 0 (server default) or up to 1000000")
	case maxBytes < 0:
		return mcpShape{}, errors.New("max_bytes cannot be negative")
	}

	out := mcpShape{cellChars: s.mcpCfg().MaxCellChars, maxBytes: maxBytes}

	switch {
	case cellChars == -1:
		out.cellChars = 0
	case cellChars > 0:
		out.cellChars = cellChars
	}

	return out, nil
}

// fitBytes keeps the leading rows of a result whose JSON fits the byte cap,
// at least one, and reports whether rows were dropped.
func fitBytes(r *mcpResult, maxBytes int) bool {
	if maxBytes <= 0 || len(r.Rows) == 0 {
		return false
	}

	size := 0

	for i, row := range r.Rows {
		b, _ := json.Marshal(row)
		size += len(b) + 1

		if size > maxBytes && i > 0 {
			r.Rows = r.Rows[:i]
			r.RowCount = i
			r.Truncated = true

			return true
		}
	}

	return false
}

// toShapedResult converts a result set for the model.
func toShapedResult(rs *engine.ResultSet, shape mcpShape) mcpResult {
	out := toMCPResult(rs, shape.cellChars)

	if fitBytes(&out, shape.maxBytes) {
		// Only the cells of the rows kept count as cut.
		out.CellsTruncated = 0

		for _, row := range rs.Rows[:len(out.Rows)] {
			for _, v := range row {
				if _, cut := shortenCell(v, shape.cellChars); cut {
					out.CellsTruncated++
				}
			}
		}
	}

	return out
}

// rowResults counts the results that return rows. Paging runs the whole
// script again, which only lines up when one statement returns rows.
func rowResults(results []*engine.ResultSet) int {
	n := 0

	for _, rs := range results {
		if rs.Kind == "rows" {
			n++
		}
	}

	return n
}

// shortenCell cuts a long text value; it reports whether it did.
func shortenCell(v any, maxChars int) (any, bool) {
	if str, ok := v.(string); ok && maxChars > 0 && utf8.RuneCountInString(str) > maxChars {
		return string([]rune(str)[:maxChars]) + "…", true
	}

	return v, false
}

// instanceName names the dataport instance a caller reached, for responses
// that must say where they came from.
func instanceName(base string) string {
	if u, err := url.Parse(base); err == nil && u.Host != "" {
		return u.Host + strings.TrimRight(u.Path, "/")
	}

	return base
}

// instanceSetting holds a random id all replicas of one store share; links
// carry a tag of it, so another instance can tell a link is not its own.
const instanceSetting = "instance_id"

// instanceTag is the short tag of this store's instance id.
func (s *Server) instanceTag(ctx context.Context) (string, error) {
	s.settingsMu.RLock()
	tag := s.tag
	s.settingsMu.RUnlock()

	if tag != "" {
		return tag, nil
	}

	id, err := s.store.GetSetting(ctx, instanceSetting)
	if errors.Is(err, store.ErrNotFound) {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}

		id, err = s.store.SetSettingOnce(ctx, instanceSetting, hex.EncodeToString(b))
	}

	if err != nil {
		return "", err
	}

	tag = hashOf(id)[:8]

	s.settingsMu.Lock()
	s.tag = tag
	s.settingsMu.Unlock()

	return tag, nil
}
