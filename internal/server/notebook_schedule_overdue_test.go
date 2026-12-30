package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestScheduleWritesToAllowedProduction(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	files := t.TempDir()
	db := map[string]*sql.DB{}
	for _, name := range []string{"src", "prod"} {
		d, err := sql.Open("sqlite", filepath.Join(files, name+".db"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }()
		if _, err := d.Exec("CREATE TABLE t (id INTEGER); INSERT INTO t VALUES (1), (2)"); err != nil {
			t.Fatal(err)
		}
		db[name] = d
	}
	if err := engine.ConfigureFiles(files); err != nil {
		t.Fatal(err)
	}
	sqlite := func(name string, production bool) string {
		return addAPI(t, env, name, "", func(c *store.Connection) {
			c.DBType, c.Host, c.Database, c.Options, c.Production = "sqlite", "", name+".db", map[string]string{}, production
		})
	}
	src, prod := sqlite("src", false), sqlite("prod", true)
	note := func(path string, c notebook.Cell) store.Notebook {
		c.Path, c.Write = "w", true
		return saveNote(t, env, path, c)
	}
	insert := note("insert", notebook.Cell{ConnectionID: prod, SQL: "INSERT INTO t VALUES (3)"})
	wipe := note("wipe", notebook.Cell{ConnectionID: src, SQL: "SELECT id + 10 AS id FROM t", Transfer: &notebook.Transfer{ConnectionID: prod, Table: "t", Wipe: true, Batch: 100}})
	run := func(n store.Notebook, everyRow bool) error {
		t.Helper()
		v := &store.NotebookSchedule{NotebookID: n.ID, UserID: env.alice.ID, Name: "s", CronSpec: "@hourly", AllowEveryRow: everyRow}
		if err := env.st.SaveNotebookSchedule(ctx, v); err != nil {
			t.Fatal(err)
		}
		r, err := env.srv.startScheduledRun(ctx, v)
		if err != nil {
			return err
		}
		if got := waitRun(t, env, r.ID); got.Status != "completed" {
			t.Fatalf("%s %+v", got.Info, env.srv.runErrors(ctx, r.ID))
		}
		return nil
	}
	sum := func() (n int) {
		t.Helper()
		if err := db["prod"].QueryRow("SELECT sum(id) FROM t").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, n := range []store.Notebook{insert, wipe} {
		if err := run(n, true); err == nil || !strings.Contains(err.Error(), "administrator") || sum() != 3 {
			t.Fatal(n.Path, err)
		}
	}
	c, _ := env.st.GetConnection(ctx, prod)
	c.Options["allow_scheduled"] = "true"
	if err := env.st.UpdateConnection(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := run(insert, false); err != nil || sum() != 6 {
		t.Fatal(err, sum())
	}
	// Emptying a table takes the schedule's own permission besides.
	if err := run(wipe, false); err == nil || sum() != 6 {
		t.Fatal(err, sum())
	}
	if err := run(wipe, true); err != nil || sum() != 23 {
		t.Fatal(err, sum())
	}
	// By hand a write asks, by SQL and by transfer alike.
	runNote(t, env, insert, notebookRunRequest{}, 409)
	runNote(t, env, wipe, notebookRunRequest{}, 409)
	fill := note("fill", notebook.Cell{ConnectionID: src, SQL: "SELECT id FROM t", Transfer: &notebook.Transfer{ConnectionID: prod, Table: "t", Batch: 100}})
	asked := runNote(t, env, fill, notebookRunRequest{}, 409)
	if sum() != 23 || !strings.Contains(asked.Cells[0].SQL, "Transfer target: prod") {
		t.Fatalf("%d %+v", sum(), asked)
	}
	runNote(t, env, fill, notebookRunRequest{Confirmations: map[string]string{"w": asked.Cells[0].Confirmation}}, 200)
	if sum() != 26 {
		t.Fatal(sum())
	}
	runNote(t, env, wipe, notebookRunRequest{AllowWrites: true}, 200)
	if sum() != 23 {
		t.Fatal(sum())
	}

	// Published endpoints have a permission of their own.
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPDDL}); err != nil {
		t.Fatal(err)
	}
	raw, hash, _ := auth.NewAccessToken()
	if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: env.alice.ID, Name: "t", TokenHash: hash}); err != nil {
		t.Fatal(err)
	}
	all := note("all", notebook.Cell{ConnectionID: prod, SQL: "UPDATE t SET id = id + 1"})
	for _, n := range []store.Notebook{insert, wipe, all} {
		if err := env.st.PublishNotebook(ctx, n.ID, n.Version, true); err != nil {
			t.Fatal(err)
		}
	}
	post := func(method, path string, code, want int) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/run/"+path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+raw)
		w := httptest.NewRecorder()
		env.srv.mux.ServeHTTP(w, r)
		if w.Code != code || sum() != want {
			t.Fatal(method, path, w.Code, sum(), w.Body.String())
		}
	}
	for _, path := range []string{"insert", "wipe", "all"} {
		post("POST", path, 403, 23)
	}
	c, _ = env.st.GetConnection(ctx, prod)
	c.Options = map[string]string{"allow_endpoints": "true"}
	if err := env.st.UpdateConnection(ctx, c); err != nil {
		t.Fatal(err)
	}
	post("GET", "insert", 403, 23)
	post("POST", "insert", 200, 26)
	post("POST", "all", 200, 29)
	post("POST", "wipe", 200, 23)
	// Neither permission stands for the other.
	if err := run(insert, true); err == nil || sum() != 23 {
		t.Fatal(err, sum())
	}
}

func TestScheduleOverdue(t *testing.T) {
	for _, c := range []struct {
		cron  string
		hours int
		ok    bool
	}{{"0 3 * * *", 24, false}, {"0 3 * * *", 26, true}, {"0 3 * * 1-5", 48, false}, {"0 3 * * 1-5", 74, true}, {"* 9-17 * * 1-5", 24, false}, {"0 3 1 * *", 700, false}, {"0 3 1 * *", 750, true}, {"@hourly", -1, false}, {"@hourly", 0, true}} {
		if err := checkAlertAfter(c.cron, c.hours); (err == nil) != c.ok {
			t.Errorf("%s %d: %v", c.cron, c.hours, err)
		}
	}

	env := newMCPEnv(t, "")
	ctx := context.Background()
	hook := make(chan failureNotice, 10)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var f failureNotice
		_ = json.NewDecoder(r.Body).Decode(&f)
		hook <- f
	}))
	defer hookSrv.Close()
	admin := &store.User{ID: "root", Username: "root", Role: store.RoleAdmin}
	if w := scheduleHTTP(t, env, admin, "PUT", "", map[string]any{"webhook_enabled": true, "webhook_url": hookSrv.URL}, env.srv.adminSetNotifications); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	n := saveNote(t, env, "job", notebook.Cell{Path: "one", ConnectionID: mustConnection(t, env.st, env.alice, "shop").ID, SQL: "SELECT 1"})
	w := scheduleHTTP(t, env, env.alice, "POST", "", notebookScheduleRequest{NotebookID: n.ID, Name: "s", CronSpec: "0 0 * * *", Enabled: true, AlertAfterHours: 30}, env.srv.saveNotebookSchedule)
	var id struct{ ID string }
	if err := json.Unmarshal(w.Body.Bytes(), &id); err != nil || id.ID == "" {
		t.Fatal(w.Body.String())
	}
	get := func() *store.NotebookSchedule {
		t.Helper()
		v, err := env.st.GetNotebookSchedule(ctx, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	check := func(at time.Time, told bool) {
		t.Helper()
		env.srv.checkOverdue(ctx, get(), at)
		select {
		case f := <-hook:
			if !told || f.Event != "notebook.schedule.overdue" || !strings.Contains(f.Text, "no run has completed") {
				t.Fatalf("%+v", f)
			}
		case <-time.After(300 * time.Millisecond):
			if told {
				t.Fatal("not told")
			}
		}
		if get().Overdue != told {
			t.Fatal(get().Overdue)
		}
	}
	now := time.Now()
	check(now.Add(29*time.Hour), false)
	check(now.Add(31*time.Hour), true)
	env.srv.checkOverdue(ctx, get(), now.Add(90*time.Hour))
	r, err := env.srv.startScheduledRun(ctx, get())
	if err != nil {
		t.Fatal(err)
	}
	waitRun(t, env, r.ID)
	for range 200 {
		if get().LastSuccessAt > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if v := get(); v.LastSuccessAt == 0 || v.Overdue || len(hook) != 0 {
		t.Fatalf("%+v %d", v, len(hook))
	}
	check(time.Now().Add(29*time.Hour), false)
	check(time.Now().Add(31*time.Hour), true)
}
