package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/config"
)

// stores returns the stores to test against: SQLite always, and PostgreSQL
// when DATAPORT_TEST_POSTGRES_DSN is set (make env provides one at
// postgres://postgres:pw@127.0.0.1:55432/postgres?sslmode=disable).
func stores(t *testing.T) map[string]*Store {
	t.Helper()

	ctx := context.Background()
	out := map[string]*Store{}

	lite, err := New(ctx, config.Store{Type: "sqlite", TablePrefix: "dataport_", DSN: "file:" + filepath.Join(t.TempDir(), "t.db")}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = lite.Close() })
	out["sqlite"] = lite

	if dsn := os.Getenv("DATAPORT_TEST_POSTGRES_DSN"); dsn != "" {
		// A fresh prefix per test keeps runs apart in one database.
		prefix := "dpt" + strings.ToLower(NewID()[20:]) + "_"

		pg, err := New(ctx, config.Store{Type: "postgres", TablePrefix: prefix, DSN: dsn}, "")
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(func() {
			dropPrefixed(t, pg.db, prefix)
			_ = pg.Close()
		})

		out["postgres"] = pg
	}

	return out
}

func dropPrefixed(t *testing.T, db *sql.DB, prefix string) {
	t.Helper()

	rows, err := db.Query("SELECT tablename FROM pg_tables WHERE schemaname = current_schema() AND starts_with(tablename, $1)", prefix)
	if err != nil {
		t.Log(err)

		return
	}

	var names []string

	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, `"`+n+`"`)
	}

	_ = rows.Close()

	if len(names) > 0 {
		if _, err := db.Exec("DROP TABLE " + strings.Join(names, ", ") + " CASCADE"); err != nil {
			t.Log(err)
		}
	}
}

func TestLimitsMerge(t *testing.T) {
	base := Limits{MaxOpen: 5, MaxIdle: 5, MaxLifetimeSec: 3600, MaxIdleTimeSec: 300}

	if got := base.Merge(Limits{MaxOpen: 2, MaxIdleTimeSec: 60}); got != (Limits{MaxOpen: 2, MaxIdle: 5, MaxLifetimeSec: 3600, MaxIdleTimeSec: 60}) {
		t.Fatalf("merge: %+v", got)
	}

	if got := base.Merge(Limits{}); got != base {
		t.Fatalf("empty merge must keep the base: %+v", got)
	}
}

func TestStore(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) { exercise(t, s) })
	}
}

func exercise(t *testing.T, s *Store) {
	ctx := context.Background()

	must := func(err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	// users
	admin := &User{Username: "root", PasswordHash: "h", Role: RoleAdmin, Email: "Root@Example.com"}
	must(s.CreateUser(ctx, admin))

	ayse := &User{Username: "ayse", PasswordHash: "h", Role: RoleUser, Email: "ayse@example.com"}
	must(s.CreateUser(ctx, ayse))

	if err := s.CreateUser(ctx, &User{Username: "ayse", PasswordHash: "h", Role: RoleUser}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate username: %v", err)
	}

	if n, err := s.CountActiveAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("admins %d %v", n, err)
	}

	if u, err := s.GetUserByEmail(ctx, "root@EXAMPLE.com"); err != nil || u.ID != admin.ID {
		t.Fatalf("email lookup ignores case: %v %v", u, err)
	}

	must(s.TouchUserLogin(ctx, ayse.ID))
	must(s.SetUserPassword(ctx, ayse.ID, "h2"))

	// groups
	g := &Group{Name: "analysts", MemberIDs: []string{ayse.ID}}
	must(s.CreateGroup(ctx, g))

	if list, err := s.ListGroups(ctx); err != nil || len(list) != 1 || !slices.Equal(list[0].MemberIDs, []string{ayse.ID}) {
		t.Fatalf("groups %+v %v", list, err)
	}

	// connections and grants
	c := &Connection{Name: "Shop", DBType: "postgres", Host: "h", Options: map[string]string{"sslmode": "disable"},
		ReadOnly: false, Access: []Access{{SubjectType: SubjectGroup, SubjectID: g.ID, ReadOnly: true}}}
	must(s.CreateConnection(ctx, c))

	c2 := &Connection{Name: "Own", DBType: "postgres", Host: "h", UserCredentials: true,
		Access: []Access{{SubjectType: SubjectUser, SubjectID: ayse.ID, ReadOnly: false}}}
	must(s.CreateConnection(ctx, c2))

	if err := s.CreateConnection(ctx, &Connection{Name: "Shop", DBType: "postgres", Host: "h"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate connection name: %v", err)
	}

	got, err := s.GetConnection(ctx, c.ID)
	if err != nil || got.Options["sslmode"] != "disable" || len(got.Access) != 1 {
		t.Fatalf("connection %+v %v", got, err)
	}

	grants, err := s.ListGrants(ctx, ayse)
	if err != nil || len(grants) != 2 {
		t.Fatalf("grants %v %v", grants, err)
	}

	for _, gr := range grants {
		if gr.Connection.ID == c.ID && !gr.ReadOnly {
			t.Fatal("group grant is read-only")
		}

		if gr.Connection.ID == c2.ID && (gr.ReadOnly || !gr.View().UserCredentials) {
			t.Fatalf("own account grant: %+v", gr.View())
		}
	}

	// own accounts
	must(s.SetCredential(ctx, &Credential{ConnectionID: c2.ID, UserID: ayse.ID, Username: "a", PasswordEnc: "x"}))
	must(s.SetCredential(ctx, &Credential{ConnectionID: c2.ID, UserID: ayse.ID, Username: "b", PasswordEnc: "y"}))

	if cred, err := s.GetCredential(ctx, c2.ID, ayse.ID); err != nil || cred.Username != "b" {
		t.Fatalf("credential upsert %+v %v", cred, err)
	}

	if m, err := s.UserCredentials(ctx, ayse.ID); err != nil || m[c2.ID].Username != "b" {
		t.Fatalf("user credentials %v %v", m, err)
	}

	// Pool limits round-trip on connections and on users' own accounts.
	got.Limits = Limits{MaxOpen: 8, MaxLifetimeSec: 600}
	must(s.UpdateConnection(ctx, got))

	if again, _ := s.GetConnection(ctx, c.ID); again.Limits != got.Limits {
		t.Fatalf("connection limits %+v", again.Limits)
	}

	must(s.SetCredential(ctx, &Credential{ConnectionID: c2.ID, UserID: ayse.ID, Username: "b", PasswordEnc: "y", Limits: Limits{MaxOpen: 2}}))

	if cred, _ := s.GetCredential(ctx, c2.ID, ayse.ID); cred.Limits.MaxOpen != 2 {
		t.Fatalf("credential limits %+v", cred.Limits)
	}

	// query log: search must take "?" and "%" as text, not placeholders.
	for i, q := range []string{"SELECT 1", "SELECT * FROM t WHERE a = '?'", "select 50% off"} {
		must(s.AddQueryLog(ctx, &QueryLog{UserID: ayse.ID, Username: "ayse", ConnectionID: c.ID, ConnectionName: "Shop",
			SQL: q, Status: "ok", CreatedAt: time.Now().UnixMilli() + int64(i)}))
	}

	if logs, err := s.ListQueryLog(ctx, QueryLogFilter{Search: "'?'"}); err != nil || len(logs) != 1 {
		t.Fatalf("search with ?: %d %v", len(logs), err)
	}

	if logs, err := s.ListQueryLog(ctx, QueryLogFilter{UserID: ayse.ID, Limit: 2}); err != nil || len(logs) != 2 || logs[0].SQL != "select 50% off" {
		t.Fatalf("log order and limit: %v %v", logs, err)
	}

	// saved queries, settings, identities, sessions
	sq := &SavedQuery{UserID: ayse.ID, Name: "q", SQL: "SELECT ?"}
	must(s.CreateSavedQuery(ctx, sq))

	if got, err := s.GetSavedQuery(ctx, ayse.ID, sq.ID); err != nil || got.SQL != "SELECT ?" {
		t.Fatalf("saved query keeps ?: %+v %v", got, err)
	}

	must(s.SetSetting(ctx, "sso", `{"a":1}`))
	must(s.SetSetting(ctx, "sso", `{"a":2}`))

	if v, err := s.GetSetting(ctx, "sso"); err != nil || v != `{"a":2}` {
		t.Fatalf("setting %q %v", v, err)
	}

	must(s.LinkIdentity(ctx, &Identity{Provider: "idp", Subject: "s", UserID: ayse.ID}))
	must(s.CreateSession(ctx, &Session{TokenHash: "t", UserID: ayse.ID, CreatedAt: 1, ExpiresAt: 1, LastSeenAt: 1}))

	if n, err := s.DeleteExpiredSessions(ctx); err != nil || n != 1 {
		t.Fatalf("expired sessions %d %v", n, err)
	}

	// Deleting the user cascades to grants, members, accounts and identities.
	must(s.DeleteUser(ctx, ayse.ID))

	if _, err := s.GetCredential(ctx, c2.ID, ayse.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("credential must go with the user: %v", err)
	}

	if _, err := s.GetIdentity(ctx, "idp", "s"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("identity must go with the user: %v", err)
	}

	if got, _ := s.GetConnection(ctx, c2.ID); len(got.Access) != 0 {
		t.Fatalf("direct grant must go with the user: %+v", got.Access)
	}

	must(s.DeleteConnection(ctx, c.ID))
	must(s.DeleteGroup(ctx, g.ID))
}

func TestSQLiteFile(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	for name, dsn := range map[string]string{
		"default": "",
		"path":    filepath.Join(dir, "sub", "app.db"),
		"uri":     "file:" + filepath.Join(dir, "uri", "app.db") + "?cache=shared",
	} {
		t.Run(name, func(t *testing.T) {
			data := filepath.Join(dir, "data-"+name)

			s, err := New(ctx, config.Store{Type: "sqlite", TablePrefix: "dataport_", DSN: dsn}, data)
			if err != nil {
				t.Fatal(err)
			}

			_ = s.Close()

			want := filepath.Join(data, "dataport.db")
			if dsn != "" {
				want = strings.TrimPrefix(strings.Split(dsn, "?")[0], "file:")
			}

			if _, err := os.Stat(want); err != nil {
				t.Fatalf("database file not at %s: %v", want, err)
			}
		})
	}
}

// TestMigrateDSN runs the migrations with a separate account that owns the
// tables, while the application connects with one that may only use them.
func TestMigrateDSN(t *testing.T) {
	dsn := os.Getenv("DATAPORT_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("DATAPORT_TEST_POSTGRES_DSN is not set")
	}

	ctx := context.Background()

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()

	schema := "dpm" + strings.ToLower(NewID()[20:])

	for _, q := range []string{
		"DROP ROLE IF EXISTS " + schema + "_app",
		"CREATE ROLE " + schema + "_app LOGIN PASSWORD 'app-pw'",
		"CREATE SCHEMA " + schema,
		"GRANT USAGE ON SCHEMA " + schema + " TO " + schema + "_app",
		"ALTER DEFAULT PRIVILEGES IN SCHEMA " + schema + " GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO " + schema + "_app",
	} {
		if _, err := admin.ExecContext(ctx, q); err != nil {
			t.Fatal(q, err)
		}
	}

	t.Cleanup(func() {
		_, _ = admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		_, _ = admin.ExecContext(ctx, "DROP OWNED BY "+schema+"_app")
		_, _ = admin.ExecContext(ctx, "DROP ROLE "+schema+"_app")
	})

	withSchema := func(d string) string {
		sep := "?"
		if strings.Contains(d, "?") {
			sep = "&"
		}

		return d + sep + "search_path=" + schema
	}

	appDSN := strings.Replace(withSchema(dsn), "postgres:pw@", schema+"_app:app-pw@", 1)

	// The application account cannot create tables, so this only works
	// through the migration connection.
	if _, err := New(ctx, config.Store{Type: "postgres", TablePrefix: "dataport_", DSN: appDSN}, ""); err == nil {
		t.Fatal("the application account created the tables")
	}

	s, err := New(ctx, config.Store{Type: "postgres", TablePrefix: "dataport_", DSN: appDSN, MigrateDSN: withSchema(dsn)}, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()

	if err := s.CreateUser(ctx, &User{Username: "u1", PasswordHash: "x", Role: RoleUser}); err != nil {
		t.Fatalf("the application account cannot use the tables: %v", err)
	}
}

// Paging the query log by the last entry's time and id shows every entry,
// also several made in the same millisecond.
func TestQueryLogPagesSameMillisecond(t *testing.T) {
	ctx := context.Background()

	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			for range 5 {
				if err := s.AddQueryLog(ctx, &QueryLog{UserID: "u", SQL: "select 1", Status: "ok", CreatedAt: 1000}); err != nil {
					t.Fatal(err)
				}
			}

			seen := map[string]bool{}
			f := QueryLogFilter{UserID: "u", Limit: 2}
			for range 10 {
				page, err := s.ListQueryLog(ctx, f)
				if err != nil {
					t.Fatal(err)
				}
				if len(page) == 0 {
					break
				}
				for _, l := range page {
					if seen[l.ID] {
						t.Fatalf("entry %s shown twice", l.ID)
					}
					seen[l.ID] = true
				}
				last := page[len(page)-1]
				f.Before, f.BeforeID = last.CreatedAt, last.ID
			}

			if len(seen) != 5 {
				t.Fatalf("paged %d of 5 entries", len(seen))
			}
		})
	}
}

// Numbered pages: the count ignores paging, offset skips whole entries and
// the "error" status takes unreachable connections too.
func TestQueryLogCountOffsetStatus(t *testing.T) {
	ctx := context.Background()

	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			for i, st := range []string{"ok", "ok", "error", "unreachable", "rejected"} {
				if err := s.AddQueryLog(ctx, &QueryLog{UserID: "u", SQL: "select 1", Status: st, CreatedAt: int64(1000 + i)}); err != nil {
					t.Fatal(err)
				}
			}

			f := QueryLogFilter{UserID: "u", Limit: 2, Offset: 2}
			if n, err := s.CountQueryLog(ctx, f); err != nil || n != 5 {
				t.Fatalf("count: %d %v", n, err)
			}
			page, err := s.ListQueryLog(ctx, f)
			if err != nil || len(page) != 2 || page[0].Status != "error" || page[1].Status != "ok" {
				t.Fatalf("offset page: %+v %v", page, err)
			}

			f = QueryLogFilter{UserID: "u", Status: "error"}
			if n, err := s.CountQueryLog(ctx, f); err != nil || n != 2 {
				t.Fatalf("error count: %d %v", n, err)
			}
		})
	}
}

// The last active admin can be neither demoted nor deleted; the check runs
// in the same transaction as the change.
func TestLastAdmin(t *testing.T) {
	ctx := context.Background()

	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			a := &User{Username: "a", PasswordHash: "x", Role: RoleAdmin}
			b := &User{Username: "b", PasswordHash: "x", Role: RoleAdmin}
			for _, u := range []*User{a, b} {
				if err := s.CreateUser(ctx, u); err != nil {
					t.Fatal(err)
				}
			}

			demoted := *a
			demoted.Role, demoted.PasswordHash = RoleUser, ""
			if err := s.UpdateUser(ctx, &demoted); err != nil {
				t.Fatal(err)
			}

			last := *b
			last.Disabled, last.PasswordHash = true, ""
			if err := s.UpdateUser(ctx, &last); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("disable the last admin: %v", err)
			}

			if err := s.DeleteUser(ctx, b.ID); !errors.Is(err, ErrLastAdmin) {
				t.Fatalf("delete the last admin: %v", err)
			}

			// A user who is not an admin is not counted.
			if err := s.DeleteUser(ctx, a.ID); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// On PostgreSQL a second demotion waits for the first to commit, then sees
// it: without the lock both would count the other as still admin.
func TestLastAdminLockPostgres(t *testing.T) {
	s, ok := stores(t)["postgres"]
	if !ok {
		t.Skip("DATAPORT_TEST_POSTGRES_DSN not set")
	}

	ctx := context.Background()
	a := &User{Username: "a", PasswordHash: "x", Role: RoleAdmin}
	b := &User{Username: "b", PasswordHash: "x", Role: RoleAdmin}
	for _, u := range []*User{a, b} {
		if err := s.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}

	demote := func(tx *sql.Tx, id string) error {
		check, err := s.guardAdmins(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.q("UPDATE "+s.t("users")+" SET role = ? WHERE id = ?"), RoleUser, id); err != nil {
			return err
		}
		return check()
	}

	first, _ := s.db.BeginTx(ctx, nil)
	if err := demote(first, a.ID); err != nil {
		t.Fatal(err)
	}

	second := make(chan error, 1)
	go func() {
		tx, _ := s.db.BeginTx(ctx, nil)
		err := demote(tx, b.ID)
		if err != nil {
			_ = tx.Rollback()
		} else {
			err = tx.Commit()
		}
		second <- err
	}()

	time.Sleep(200 * time.Millisecond)
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-second; !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("second demotion: %v", err)
	}
}

// Exports read back over MCP keep their flags and chunks on every store.
func TestMCPExports(t *testing.T) {
	for name, s := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()

			must := func(err error) {
				t.Helper()

				if err != nil {
					t.Fatal(err)
				}
			}

			u := &User{Username: "ayse", PasswordHash: "h", Role: RoleUser}
			must(s.CreateUser(ctx, u))

			c := &Connection{Name: "Shop", DBType: "postgres", Host: "h"}
			must(s.CreateConnection(ctx, c))

			create := func(expires time.Time) *MCPExport {
				e := &MCPExport{UserID: u.ID, TokenID: "t", ConnectionID: c.ID, Filename: "x.csv", Format: "csv", ChunkSize: 4, ExpiresAt: expires.UnixMilli()}
				must(s.CreateMCPExport(ctx, e))

				return e
			}

			e := create(time.Now().Add(time.Hour))

			if _, _, err := s.LastMCPExportChunk(ctx, e.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("no chunk yet: %v", err)
			}

			for i, d := range []string{"a", "b", "c"} {
				must(s.AddMCPExportChunk(ctx, e.ID, i, d))
			}

			if seq, d, err := s.LastMCPExportChunk(ctx, e.ID); err != nil || seq != 2 || d != "c" {
				t.Fatalf("last chunk %d %q %v", seq, d, err)
			}

			if got, err := s.MCPExportChunks(ctx, e.ID, 1, 1); err != nil || !slices.Equal(got, []string{"b"}) {
				t.Fatalf("chunks %v %v", got, err)
			}

			// Without a heartbeat it reads as cut off, until one comes.
			beat := func(at int64) *MCPExport {
				_, err := s.exec(ctx, "UPDATE "+s.t("mcp_exports")+" SET heartbeat_at = ? WHERE id = ?", at, e.ID)
				must(err)

				got, err := s.GetMCPExport(ctx, u.ID, e.ID)
				must(err)

				return got
			}

			if got, err := s.GetMCPExport(ctx, u.ID, e.ID); err != nil || got.Interrupted() {
				t.Fatalf("new export %+v %v", got, err)
			}

			if !beat(now() - 3*time.Minute.Milliseconds()).Interrupted() {
				t.Fatal("an export without a heartbeat is cut off")
			}

			if beat(0).Interrupted() {
				t.Fatal("an export of an older version has no heartbeat to miss")
			}

			beat(1)

			if ok, err := s.HeartbeatMCPExport(ctx, e.ID); err != nil || !ok {
				t.Fatalf("heartbeat %v %v", ok, err)
			}

			if got, err := s.GetMCPExport(ctx, u.ID, e.ID); err != nil || got.Interrupted() {
				t.Fatalf("after a heartbeat %+v %v", got, err)
			}

			if ok, err := s.HeartbeatMCPExport(ctx, "gone"); err != nil || ok {
				t.Fatalf("heartbeat of a missing export %v %v", ok, err)
			}

			beat(1)
			must(s.FinishMCPExport(ctx, e.ID, 9, 3, true))

			if got, err := s.GetMCPExport(ctx, u.ID, e.ID); err != nil || !got.Complete || !got.Truncated || got.Bytes != 9 || got.Rows != 3 {
				t.Fatalf("finished %+v %v", got, err)
			}

			must(s.FailMCPExport(ctx, e.ID, "boom"))

			if got, err := s.GetMCPExport(ctx, u.ID, e.ID); err != nil || got.Error != "boom" || got.Interrupted() {
				t.Fatalf("failed %+v %v", got, err)
			}

			old := create(time.Now().Add(-time.Hour))
			must(s.AddMCPExportChunk(ctx, old.ID, 0, "a"))

			if n, err := s.DeleteExpiredMCPExports(ctx); err != nil || n != 1 {
				t.Fatalf("expired %d %v", n, err)
			}
		})
	}
}
