package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestScheduleRetriesSkipsAndLostRuns(t *testing.T) {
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
	told := func() failureNotice {
		t.Helper()
		select {
		case f := <-hook:
			return f
		case <-time.After(5 * time.Second):
			t.Fatal("no notification")
			return failureNotice{}
		}
	}
	n := saveNote(t, env, "job", notebook.Cell{Path: "one", ConnectionID: mustConnection(t, env.st, env.alice, "shop").ID, SQL: "SELECT * FROM missing_table"})
	req := notebookScheduleRequest{NotebookID: n.ID, Name: "s", CronSpec: "0 0 1 1 *", Enabled: true, Retries: 1, RetryMinutes: 7}
	bad := req
	bad.Retries = 11
	if w := scheduleHTTP(t, env, env.alice, "POST", "", bad, env.srv.saveNotebookSchedule); w.Code != 400 {
		t.Fatal(w.Code)
	}
	w := scheduleHTTP(t, env, env.alice, "POST", "", req, env.srv.saveNotebookSchedule)
	var id struct{ ID string }
	_ = json.Unmarshal(w.Body.Bytes(), &id)
	get := func() *store.NotebookSchedule {
		t.Helper()
		v, err := env.st.GetNotebookSchedule(ctx, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	settled := func() *store.NotebookSchedule {
		t.Helper()
		for range 200 {
			if v := get(); v.LastRunID != "" && v.SettledRun == v.LastRunID && (v.RetryAt > 0 || v.Attempt == v.Retries) {
				return v
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("not settled: %+v", get())
		return nil
	}
	dispatch := func(at time.Time) {
		t.Helper()
		if err := env.srv.dispatchNotebookSchedules(ctx, at); err != nil {
			t.Fatal(err)
		}
	}

	// Turned off meanwhile it is not tried again, so the failure is told.
	off := get()
	off.Enabled = false
	if err := env.st.SaveNotebookSchedule(ctx, off); err != nil {
		t.Fatal(err)
	}
	if env.srv.tryAgain(ctx, &store.NotebookSchedule{ID: off.ID, CronSpec: off.CronSpec, Retries: 1, RetryMinutes: 1}) {
		t.Fatal("a schedule turned off is tried again")
	}
	off.Enabled = true
	if err := env.st.SaveNotebookSchedule(ctx, off); err != nil {
		t.Fatal(err)
	}

	// The first failure plans another attempt without telling anyone.
	if _, err := env.srv.startScheduledRun(ctx, get()); err != nil {
		t.Fatal(err)
	}
	v := settled()
	first := v.LastRunID
	if v.Attempt != 1 || v.RetryAt < time.Now().Add(6*time.Minute).UnixMilli() || len(hook) != 0 {
		t.Fatalf("%+v", v)
	}
	dispatch(time.Now())
	if get().LastRunID != first {
		t.Fatal("tried again too early")
	}
	dispatch(time.Now().Add(8 * time.Minute))
	if v = settled(); v.LastRunID == first || v.RetryAt != 0 {
		t.Fatalf("%+v", v)
	}
	if f := told(); f.Schedule.Name != "s" || f.Run.ID != v.LastRunID {
		t.Fatalf("%+v", f)
	}

	// Who ran it reads why it failed; the shared history does not tell.
	read := func(user *store.User) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/", nil)
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, user))
		r.SetPathValue("note", n.ID)
		r.SetPathValue("run", v.LastRunID)
		w := httptest.NewRecorder()
		env.srv.notebookRunAction(w, r)
		return w
	}
	r := read(env.alice)
	run, _ := env.st.GetNotebookRun(ctx, v.LastRunID)
	if !strings.Contains(r.Body.String(), "missing_table") || strings.Contains(string(run.Info), "missing_table") {
		t.Fatal(r.Body.String(), string(run.Info))
	}
	if r := read(env.bob); r.Code != 404 {
		t.Fatal(r.Code)
	}

	// A time is skipped while the last run goes, and told once.
	going := &store.NotebookRun{NotebookID: n.ID, UserID: env.alice.ID, Source: "schedule"}
	if err := env.st.CreateNotebookRun(ctx, going); err != nil {
		t.Fatal(err)
	}
	if err := env.st.RecordNotebookScheduleRun(ctx, v.ID, going.ID, ""); err != nil {
		t.Fatal(err)
	}
	if err := env.srv.runScheduleNow(ctx, get()); err == nil {
		t.Fatal("two runs at once")
	}
	dispatch(time.Now().AddDate(1, 0, 0))
	dispatch(time.Now().AddDate(2, 0, 0))
	if v = get(); v.LastRunID != going.ID || !strings.Contains(v.LastError, "skipped") {
		t.Fatalf("%+v", v)
	}
	if f := told(); f.Run.Status != "skipped" {
		t.Fatalf("%+v", f)
	}

	// Its server goes away: that is a failure as any other.
	if err := env.st.MaintainNotebookRuns(ctx, time.Now().Add(time.Minute).UnixMilli(), 0); err != nil {
		t.Fatal(err)
	}
	dispatch(time.Now())
	if v = get(); v.Attempt != 1 || v.RetryAt == 0 || v.SettledRun != going.ID || len(hook) != 0 {
		t.Fatalf("%+v %d", v, len(hook))
	}
	if err := env.st.SetNotebookScheduleRetry(ctx, v.ID, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := env.st.RecordNotebookScheduleRun(ctx, v.ID, going.ID+"x", ""); err != nil {
		t.Fatal(err)
	}
	dispatch(time.Now())
	if len(hook) != 0 {
		t.Fatal("a settled run was told again")
	}
}
