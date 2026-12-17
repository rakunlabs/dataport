package engine

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/store"
)

// A row limit ends an export with a whole file, in every format; NDJSON
// writes one object a line.
func TestExportRowLimit(t *testing.T) {
	root := t.TempDir()

	db, err := sql.Open("sqlite", filepath.Join(root, "x.db"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := db.Exec(`CREATE TABLE a (id INTEGER, name TEXT); INSERT INTO a VALUES (1,'x'), (2,'y'), (3,'z');
CREATE TABLE b (id INTEGER); INSERT INTO b VALUES (10), (11);
CREATE TABLE c (id INTEGER); INSERT INTO c VALUES (20);`); err != nil {
		t.Fatal(err)
	}

	_ = db.Close()

	if err := ConfigureFiles(root); err != nil {
		t.Fatal(err)
	}
	defer ConfigureFiles("") //nolint:errcheck

	m := NewManager(store.Limits{MaxOpen: 2}, time.Minute)
	defer m.Close()

	c := &store.Connection{ID: "x", DBType: "sqlite", Database: "x.db"}

	export := func(req ExportRequest) (string, *ExportStats) {
		t.Helper()

		var buf bytes.Buffer

		req.Timeout = 10 * time.Second

		stats, err := m.Export(context.Background(), c, "", req, &buf)
		if err != nil {
			t.Fatal(err)
		}

		return buf.String(), stats
	}

	out, stats := export(ExportRequest{Query: "SELECT id, name FROM a ORDER BY id", Format: "ndjson"})
	if out != "{\"id\": 1, \"name\": \"x\"}\n{\"id\": 2, \"name\": \"y\"}\n{\"id\": 3, \"name\": \"z\"}\n" || stats.Rows != 3 || stats.Truncated {
		t.Fatalf("ndjson: %q %+v", out, stats)
	}

	out, stats = export(ExportRequest{Query: "SELECT id FROM a ORDER BY id", Format: "csv", MaxRows: 2})
	if out != "id\n1\n2\n" || !stats.Truncated {
		t.Fatalf("csv: %q %+v", out, stats)
	}

	out, _ = export(ExportRequest{Query: "SELECT id FROM a ORDER BY id", Format: "json", MaxRows: 1})

	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("json: %v %s", err, out)
	}

	// The limit counts across tables; tables past it are left out.
	out, stats = export(ExportRequest{Tables: []string{"a", "b", "c"}, Format: "csv", MaxRows: 4})
	if stats.Rows != 4 || stats.Tables != 2 {
		t.Fatalf("zip stats: %+v", stats)
	}

	zr, err := zip.NewReader(strings.NewReader(out), int64(len(out)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("zip: %v", err)
	}

	f, _ := zr.File[1].Open()
	b, _ := io.ReadAll(f)

	if string(b) != "id\n10\n" {
		t.Fatalf("second table: %q", b)
	}

	out, stats = export(ExportRequest{Tables: []string{"a", "b"}, Format: "sql", Data: true, MaxRows: 2})
	if stats.Rows != 2 || strings.Contains(out, "INSERT INTO \"main\".\"b\"") || !strings.Contains(out, "(2, 'y');") {
		t.Fatalf("sql: %s", out)
	}

	// No row and no limit still writes a valid file.
	out, _ = export(ExportRequest{Query: "SELECT id FROM a WHERE id > 9", Format: "json"})
	if strings.TrimSpace(out) != "[\n]" && strings.TrimSpace(out) != "[]" {
		t.Fatalf("empty json: %q", out)
	}
}
