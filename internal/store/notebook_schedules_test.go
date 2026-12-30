package store

import (
	"context"
	"reflect"
	"testing"

	"github.com/rakunlabs/dataport/internal/notebook"
)

func TestNotebookScheduleStore(t *testing.T) {
	for name, st := range stores(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			claimed := func(ok bool, err error) func(bool) {
				return func(want bool) {
					t.Helper()
					if err != nil || ok != want {
						t.Fatal(ok, err)
					}
				}
			}
			u := &User{Username: "sched", Role: RoleUser, PasswordHash: "x"}
			must(st.CreateUser(ctx, u))
			n := &Notebook{OwnerID: u.ID, Name: "N", Path: "sched", Document: notebook.Document{Cells: []notebook.Cell{}}}
			must(st.SaveNotebook(ctx, n))
			v := &NotebookSchedule{NotebookID: n.ID, UserID: u.ID, Name: "s", CronSpec: "@daily", Enabled: true, Published: true, AllowEveryRow: true,
				NotifyEmails: []string{"a@example.com"}, NotifyMail: ScheduleMail{Success: true, Text: "x", HTML: true}, Retries: 2, RetryMinutes: 7, AlertAfterHours: 30, WatchSince: 5}
			must(st.SaveNotebookSchedule(ctx, v))
			get := func() *NotebookSchedule {
				t.Helper()
				got, err := st.GetNotebookSchedule(ctx, v.ID)
				must(err)
				return got
			}
			got := get()
			if !got.AllowEveryRow || got.Retries != 2 || got.RetryMinutes != 7 || got.AlertAfterHours != 30 || got.WatchSince != 5 || got.NotifyMail != v.NotifyMail || !reflect.DeepEqual(got.NotifyEmails, v.NotifyEmails) {
				t.Fatalf("%+v", got)
			}

			must(st.SetNotebookScheduleRetry(ctx, v.ID, 1, 100))
			claimed(st.ClaimNotebookScheduleRetry(ctx, v.ID, 99))(false)
			claimed(st.ClaimNotebookScheduleRetry(ctx, v.ID, 100))(true)
			claimed(st.ClaimNotebookScheduleRetry(ctx, v.ID, 100))(false)
			claimed(st.SettleNotebookScheduleRun(ctx, v.ID, "r"))(true)
			claimed(st.SettleNotebookScheduleRun(ctx, v.ID, "r"))(false)

			claimed(st.ClaimOverdueNotebookSchedule(ctx, got))(true)
			claimed(st.ClaimOverdueNotebookSchedule(ctx, got))(false)
			must(st.SucceedNotebookSchedule(ctx, v.ID, 200))
			if now := get(); now.Overdue || now.LastSuccessAt != 200 || now.Attempt != 1 || now.SettledRun != "r" {
				t.Fatalf("%+v", now)
			}
			// A success after the schedule was read is no reason to tell.
			claimed(st.ClaimOverdueNotebookSchedule(ctx, got))(false)
			must(st.NoteNotebookSchedule(ctx, v.ID, "skipped"))
			must(st.SetNotebookScheduleRetry(ctx, v.ID, 2, 300))
			claimed(st.ClaimNotebookSchedule(ctx, v.ID, 50))(true)
			if now := get(); now.Attempt != 0 || now.RetryAt != 0 || now.LastError != "skipped" {
				t.Fatalf("%+v", now)
			}

			run := &NotebookRun{NotebookID: n.ID, UserID: u.ID, Source: "schedule"}
			must(st.CreateNotebookRun(ctx, run))
			must(st.SetNotebookRunErrors(ctx, run.ID, "sealed"))
			if e, err := st.NotebookRunErrors(ctx, run.ID); err != nil || e != "sealed" {
				t.Fatal(e, err)
			}
			must(st.SetNotebookRunOutput(ctx, run.ID, "printed"))
			if o, err := st.NotebookRunOutput(ctx, run.ID); err != nil || o != "printed" {
				t.Fatal(o, err)
			}
			claimed(st.SetNotebookState(ctx, n.ID, "one", 0))(true)
			claimed(st.SetNotebookState(ctx, n.ID, "other", 0))(false)
			claimed(st.SetNotebookState(ctx, n.ID, "two", 1))(true)
			claimed(st.SetNotebookState(ctx, n.ID, "late", 1))(false)
			if value, version, _, err := st.NotebookState(ctx, n.ID); err != nil || value != "two" || version != 2 {
				t.Fatal(value, version, err)
			}
			must(st.AskNotebookRun(ctx, run.ID, "k", "q"))
			claimed(st.AnswerNotebookRun(ctx, run.ID, "k", "yes"))(true)
			claimed(st.AnswerNotebookRun(ctx, run.ID, "k", "no"))(false)
			got.Name, got.Enabled = "t", false
			must(st.SaveNotebookSchedule(ctx, got))
			if now := get(); now.Name != "t" || now.Enabled || now.LastSuccessAt != 200 {
				t.Fatalf("%+v", now)
			}
		})
	}
}
