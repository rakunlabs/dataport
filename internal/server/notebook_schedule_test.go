package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func scheduleHTTP(t *testing.T, env *mcpEnv, user *store.User, method, id string, body any, handler func(http.ResponseWriter, *http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "/notebook-schedules", strings.NewReader(string(b)))
	r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, user))
	if id != "" {
		r.SetPathValue("schedule", id)
	}
	w := httptest.NewRecorder()
	handler(w, r)
	return w
}

func TestNextScheduleRuns(t *testing.T) {
	env := newMCPEnv(t, "")
	get := func(cron string) (int, []string) {
		r := httptest.NewRequest("GET", "/notebook-schedules/next?cron="+url.QueryEscape(cron), nil)
		w := httptest.NewRecorder()
		env.srv.nextScheduleRuns(w, r)
		var out []string
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	code, runs := get(" CRON_TZ=Asia/Tokyo 0 3 * * * ")
	if code != http.StatusOK || len(runs) != 5 {
		t.Fatal(code, runs)
	}
	last := time.Now()
	for _, run := range runs {
		at, err := time.Parse(time.RFC3339, run)
		if err != nil || !strings.HasSuffix(run, "T03:00:00+09:00") || !at.After(last) || at.Sub(last) > 24*time.Hour {
			t.Fatal(runs, err)
		}
		last = at
	}
	if _, runs := get("TZ=Asia/Tokyo\t@daily"); len(runs) != 5 || !strings.HasSuffix(runs[0], "T00:00:00+09:00") {
		t.Fatal(runs)
	}
	for _, cron := range []string{"", "0 6 * *", "@every 1s", "0 0 30 2 *"} {
		if code, _ := get(cron); code != http.StatusBadRequest {
			t.Errorf("%q: %d", cron, code)
		}
	}
}

func TestNotebookSchedules(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	grants, err := env.st.ListGrants(ctx, env.alice)
	if err != nil {
		t.Fatal(err)
	}
	var shop string
	for _, g := range grants {
		if g.Connection.Name == "shop" {
			shop = g.Connection.ID
		}
	}
	doc := notebook.Document{Cells: []notebook.Cell{{ID: "a", Path: "one", ConnectionID: shop, SQL: "SELECT 1", Enabled: true, Output: true}}}
	w := notebookHTTP(t, env, env.alice, "POST", "/notebooks", saveNotebookRequest{Name: "Report", Path: "report", Document: doc})
	if w.Code != http.StatusCreated {
		t.Fatal(w.Code, w.Body.String())
	}
	var n store.Notebook
	_ = json.Unmarshal(w.Body.Bytes(), &n)
	privateNotebooks(t, env)
	unshare(t, env, n.ID)

	// Invalid cron and notebooks the user cannot run are refused.
	if w := scheduleHTTP(t, env, env.alice, "POST", "", notebookScheduleRequest{NotebookID: n.ID, Name: "x", CronSpec: "@every 1s", Enabled: true}, env.srv.saveNotebookSchedule); w.Code != http.StatusBadRequest {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := scheduleHTTP(t, env, env.bob, "POST", "", notebookScheduleRequest{NotebookID: n.ID, Name: "x", CronSpec: "@hourly", Enabled: true}, env.srv.saveNotebookSchedule); w.Code == http.StatusCreated {
		t.Fatal("bob scheduled a notebook he cannot see")
	}

	// Several schedules on one notebook.
	var ids []string
	for _, spec := range []string{"@hourly", "0 0 * * *"} {
		w := scheduleHTTP(t, env, env.alice, "POST", "", notebookScheduleRequest{NotebookID: n.ID, Name: spec, CronSpec: spec, Enabled: true}, env.srv.saveNotebookSchedule)
		if w.Code != http.StatusCreated {
			t.Fatal(w.Code, w.Body.String())
		}
		var v notebookScheduleView
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		if v.NextRun <= time.Now().UnixMilli() || v.NotebookName != "Report" {
			t.Fatalf("%s", w.Body.String())
		}
		ids = append(ids, v.ID)
	}
	if list, _ := env.st.ListNotebookSchedules(ctx, env.bob.ID); len(list) != 0 {
		t.Fatal("bob sees alice's schedules")
	}
	if w := scheduleHTTP(t, env, env.bob, "DELETE", ids[1], nil, env.srv.deleteNotebookSchedule); w.Code != http.StatusNotFound {
		t.Fatal(w.Code)
	}

	// A draft schedule runs at its next time, once, even if dispatched twice.
	w = scheduleHTTP(t, env, env.alice, "PUT", ids[0], notebookScheduleRequest{NotebookID: n.ID, Name: "hourly", CronSpec: "@hourly", Enabled: true}, env.srv.saveNotebookSchedule)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	// The next hour is midnight when the test runs at 23:xx, where the daily
	// schedule is due too; it stays off here, so only the hourly one runs.
	w = scheduleHTTP(t, env, env.alice, "PUT", ids[1], notebookScheduleRequest{NotebookID: n.ID, Name: "daily", CronSpec: "0 0 * * *"}, env.srv.saveNotebookSchedule)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	at := time.Now().Truncate(time.Hour).Add(time.Hour + time.Second)
	for range 2 {
		if err := env.srv.dispatchNotebookSchedules(ctx, at); err != nil {
			t.Fatal(err)
		}
	}
	v, err := env.st.GetNotebookSchedule(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if v.LastRunID == "" || v.LastError != "" {
		t.Fatalf("%+v", v)
	}
	runs, _ := env.st.ListNotebookRuns(ctx, n.ID, "", 10, 0)
	if len(runs) != 1 || runs[0].Source != "schedule" || runs[0].UserID != env.alice.ID {
		t.Fatalf("%+v", runs)
	}

	// The published schedule has nothing published to run.
	w = scheduleHTTP(t, env, env.alice, "PUT", ids[1], notebookScheduleRequest{NotebookID: n.ID, Name: "daily", CronSpec: "0 0 * * *", Enabled: true, Published: true}, env.srv.saveNotebookSchedule)
	if w.Code != http.StatusOK {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := scheduleHTTP(t, env, env.alice, "POST", ids[1], nil, env.srv.runNotebookScheduleNow); w.Code != http.StatusConflict {
		t.Fatal(w.Code, w.Body.String())
	}
	if v, _ := env.st.GetNotebookSchedule(ctx, ids[1]); v.LastError != "the notebook is not published" {
		t.Fatalf("%+v", v)
	}

	// Deleting the notebook removes its schedules.
	if err := env.st.DeleteNotebook(ctx, n.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := env.st.ListNotebookSchedules(ctx, ""); len(list) != 0 {
		t.Fatalf("%d schedules left", len(list))
	}
}
