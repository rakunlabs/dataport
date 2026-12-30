package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/auth"
	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestMCPNotebookSchedules(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	api := newFakeAPI(t)
	addAPI(t, env, "api", api.URL, nil)
	addAPI(t, env, "prod-api", api.URL, func(c *store.Connection) { c.Production = true })

	connect := func(user *store.User, elicit func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)) func(string, map[string]any) (string, bool) {
		raw, hash, _ := auth.NewAccessToken()
		if err := env.st.CreateAccessToken(ctx, &store.AccessToken{UserID: user.ID, Name: "t", TokenHash: hash}); err != nil {
			t.Fatal(err)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, &mcp.ClientOptions{ElicitationHandler: elicit})
		sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: env.httpSrv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{raw, http.DefaultTransport}}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		return func(name string, args map[string]any) (string, bool) {
			t.Helper()
			res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "dataport_" + name, Arguments: args})
			if err != nil {
				t.Fatal(err)
			}
			return mustJSON(res), res.IsError
		}
	}
	asked, allow := []string{}, true
	asking := connect(env.alice, func(_ context.Context, req *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
		asked = append(asked, req.Params.Message)
		return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": allow}}, nil
	})
	silent := connect(env.alice, nil)
	must := func(out string, failed bool) string {
		t.Helper()
		if failed {
			t.Fatal(out)
		}
		return out
	}
	refused := func(want string) func(string, bool) {
		return func(out string, failed bool) {
			t.Helper()
			if !failed || !strings.Contains(out, want) {
				t.Fatalf("want %q: %s", want, out)
			}
		}
	}
	doc := func(path, target string) map[string]any {
		return map[string]any{"name": path, "path": path, "cells": []map[string]any{
			{"path": "rows", "connection": "shop", "sql": "SELECT id FROM customers"},
			{"path": "push", "sink": map[string]any{"connection": target, "from": "rows", "path": "/v1/shop/import", "body": "{{ .rows | json }}"}},
		}}
	}
	schedule := map[string]any{"notebook": "nightly", "name": "Nightly", "cron": "0 3 * * *"}
	must(silent("save_notebook", doc("nightly", "api")))
	refused("not published")(asking("save_notebook_schedule", schedule))
	must(silent("publish_notebook", map[string]any{"notebook": "nightly", "version": 1}))

	// Only the user turns a schedule on.
	refused("enabled false")(silent("save_notebook_schedule", schedule))
	allow = false
	refused("did not confirm")(asking("save_notebook_schedule", schedule))
	if list, _ := env.st.ListNotebookSchedules(ctx, ""); len(list) != 0 {
		t.Fatal("an unconfirmed schedule was saved")
	}
	schedule["enabled"] = false
	must(silent("save_notebook_schedule", schedule))
	list, _ := env.st.ListNotebookSchedules(ctx, env.alice.ID)
	if len(list) != 1 || list[0].Enabled || !list[0].Published {
		t.Fatalf("%+v", list)
	}
	id := list[0].ID
	allow, asked = true, nil
	if out := must(asking("save_notebook_schedule", map[string]any{"schedule": id, "enabled": true})); !strings.Contains(out, `"next_run"`) || !strings.Contains(out, "T03:00:00") || len(asked) != 1 || !strings.Contains(asked[0], "next runs: ") || !strings.Contains(asked[0], "/v1/shop/import") {
		t.Fatal(out, asked)
	}
	if v, _ := env.st.GetNotebookSchedule(ctx, id); !v.Enabled || v.Name != "Nightly" || v.CronSpec != "0 3 * * *" {
		t.Fatalf("%+v", v)
	}

	// The agent words the email, tries it and runs the schedule.
	mail := map[string]any{"schedule": id, "mail": map[string]any{"html": true, "text": "<b>{{ .notebook.name }}</b> {{ .attempts }}"}}
	if out := must(silent("notebook_schedule_mail", mail)); !strings.Contains(out, `\u003cb\u003enightly\u003c/b\u003e 1`) || !strings.Contains(out, `"sent":false`) {
		t.Fatal(out)
	}
	for _, success := range []bool{false, true} {
		guide := map[string]any{"schedule": id, "success": success, "mail": map[string]any{"html": true, "text": guideMailText, "success_text": guideMailText}}
		want := map[bool]string{false: "nightly: failed", true: "nightly: completed"}[success]
		if out := must(silent("notebook_schedule_mail", guide)); !strings.Contains(out, want) || !strings.Contains(out, "100 rows") {
			t.Fatal(out)
		}
	}
	if out := must(silent("notebook_guide", nil)); !strings.Contains(out, "Schedules cannot send email here") {
		t.Fatal(out)
	}
	refused("typo")(silent("notebook_schedule_mail", map[string]any{"schedule": id, "mail": map[string]any{"text": "{{ .typo }}"}}))
	refused("without allow_every_row")(silent("save_notebook_schedule", map[string]any{"schedule": id, "enabled": false, "allow_every_row": true}))
	asked = nil
	must(asking("save_notebook_schedule", map[string]any{"schedule": id, "allow_every_row": true, "retries": 2}))
	if len(asked) != 1 || !strings.Contains(asked[0], "every row") || !strings.Contains(asked[0], "2 times") {
		t.Fatal(asked)
	}
	refused("needs the user's confirmation")(silent("run_notebook_schedule", map[string]any{"schedule": id}))
	must(asking("run_notebook_schedule", map[string]any{"schedule": id}))
	ran, _ := env.st.GetNotebookSchedule(ctx, id)
	if run := waitRun(t, env, ran.LastRunID); run.Status != "completed" || len(api.take()) == 0 {
		t.Fatalf("%+v", run)
	}
	if out := must(silent("notebook_runs", map[string]any{"source": "schedule"})); !strings.Contains(out, ran.LastRunID) || !strings.Contains(out, `"notebook":"nightly"`) {
		t.Fatal(out)
	}
	refused("administrator")(silent("list_notebook_schedules", map[string]any{"all": true}))

	// One failed run tells why, unless a connection is closed to agents.
	must(silent("save_notebook", map[string]any{"name": "broken", "path": "broken", "cells": []map[string]any{{"path": "a", "connection": "shop", "sql": "SELECT * FROM missing_table"}}}))
	silent("run_notebook", map[string]any{"notebook": "broken"})
	broken, _ := env.st.ListAllNotebookRuns(ctx, store.NotebookRunFilter{Search: "broken", Limit: 1})
	if out := must(silent("notebook_runs", map[string]any{"run": broken[0].ID})); !strings.Contains(out, "missing_table") {
		t.Fatal(out)
	}
	shop := mustConnection(t, env.st, env.alice, "shop").ID
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPDDL, Connections: map[string]store.MCPMode{shop: store.MCPOff}}); err != nil {
		t.Fatal(err)
	}
	if out := must(silent("notebook_runs", map[string]any{"run": broken[0].ID})); strings.Contains(out, "missing_table") {
		t.Fatal(out)
	}
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPDDL}); err != nil {
		t.Fatal(err)
	}

	// Saving a draft it does not run is free; publishing it is not.
	next := doc("nightly", "api")
	next["notebook"], next["version"] = "nightly", 1
	must(silent("save_notebook", next))
	publish := map[string]any{"notebook": "nightly", "version": 2}
	refused("needs the user's confirmation")(silent("publish_notebook", publish))
	asked = nil
	must(asking("publish_notebook", publish))
	if len(asked) != 1 {
		t.Fatal(asked)
	}
	must(asking("save_notebook_schedule", map[string]any{"schedule": id, "published": false}))
	next["version"] = 2
	refused("needs the user's confirmation")(silent("save_notebook", next))

	// Another user neither sees nor changes it.
	bob := connect(env.bob, nil)
	if out := must(bob("list_notebook_schedules", nil)); strings.Contains(out, id) {
		t.Fatal(out)
	}
	refused("unknown schedule")(bob("delete_notebook_schedule", map[string]any{"schedule": id}))

	// A run nobody could confirm is refused before anyone is asked, and an
	// agent that may only read schedules no writes.
	must(silent("save_notebook", doc("prod", "prod-api")))
	must(silent("publish_notebook", map[string]any{"notebook": "prod", "version": 1}))
	asked = nil
	refused("production")(asking("save_notebook_schedule", map[string]any{"notebook": "prod", "name": "p", "cron": "@hourly"}))
	if err := env.st.SetMCPPolicy(ctx, env.alice.ID, &store.MCPPolicy{DefaultMode: store.MCPRead}); err != nil {
		t.Fatal(err)
	}
	refused("push")(asking("save_notebook_schedule", map[string]any{"schedule": id, "cron": "@hourly"}))
	if len(asked) != 0 {
		t.Fatal(asked)
	}
	must(silent("delete_notebook_schedule", map[string]any{"schedule": id}))

	// Publishing what an endpoint then writes unasked is the user's to say.
	target := mustConnection(t, env.st, env.alice, "prod-api")
	target.Options["allow_endpoints"] = "true"
	if err := env.st.UpdateConnection(ctx, target); err != nil {
		t.Fatal(err)
	}
	again := map[string]any{"notebook": "prod", "version": 1}
	refused("published endpoint runs")(silent("publish_notebook", again))
	must(asking("publish_notebook", again))
	if len(asked) != 1 || !strings.Contains(asked[0], "PRODUCTION: cell push") {
		t.Fatal(asked)
	}
}

// Allowing all writes of a cell does not cover one that changes every row,
// unless that is what the user saw.
func TestAllowAllAsksBeforeEveryRow(t *testing.T) {
	env := newMCPEnv(t, "")
	env.srv.cfg.Notebook.Programs = true
	prod := mustConnection(t, env.st, env.alice, "shop-prod").ID
	n := saveNote(t, env, "rows", notebook.Cell{Path: "del", Manual: true, Write: true, Template: true, ConnectionID: prod,
		SQL: "DELETE FROM customers {{ if .data.one }}WHERE id = -1{{ end }}"},
		programCell("def run(ctx):\n  for one in [True, True, False, False]:\n    ctx.run('del', data={'one': one})", false, "del"))
	n.Document.Parameters = []notebook.Parameter{{Name: "one", Type: "boolean"}}
	if err := env.st.SaveNotebook(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	var asked []string
	policy := runPolicy{source: "notebook", ask: func(_ context.Context, _ *store.NotebookRun, c notebookCellResult) (bool, error) {
		asked = append(asked, c.SQL)
		return true, nil
	}}
	out, _, err := env.srv.beginNotebookRun(context.Background(), env.alice, &n, n.Document, n.Version, notebookRunRequest{}, policy)
	if err != nil || out.Status != "completed" || len(asked) != 2 || strings.Contains(asked[1], "WHERE") {
		t.Fatalf("%v %v %+v", err, asked, out)
	}
}
