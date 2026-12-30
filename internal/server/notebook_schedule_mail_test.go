package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

func TestScheduleMail(t *testing.T) {
	env := newMCPEnv(t, "")
	ctx := context.Background()
	type sentMail struct {
		To                  []string
		Subject, Text, HTML string
	}
	sent := make(chan sentMail, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m sentMail
		_ = json.NewDecoder(r.Body).Decode(&m)
		sent <- m
		_, _ = io.WriteString(w, `{"id":"x"}`)
	}))
	defer srv.Close()
	take := func() sentMail {
		t.Helper()
		select {
		case m := <-sent:
			return m
		case <-time.After(5 * time.Second):
			t.Fatal("no email")
			return sentMail{}
		}
	}
	admin := &store.User{ID: "root", Username: "root", Role: store.RoleAdmin}
	if w := scheduleHTTP(t, env, admin, "PUT", "", map[string]any{"mail": "nightmail", "from": "dp@example.com", "to": []string{"ops@example.com"},
		"nightmail_url": srv.URL, "nightmail_key": "k", "program_to": []string{"@team.org"}}, env.srv.adminSetNotifications); w.Code != 200 {
		t.Fatal(w.Body.String())
	}

	shop := mustConnection(t, env.st, env.alice, "shop").ID
	n := saveNote(t, env, "job", notebook.Cell{Path: "one", ConnectionID: shop, Template: true, SQL: "SELECT id FROM {{ if .data.dry_run }}customers{{ else }}missing{{ end }}"})
	req := notebookScheduleRequest{NotebookID: n.ID, Name: "nightly", CronSpec: "CRON_TZ=Asia/Tokyo 0 3 * * *", NotifyEmails: []string{"a@team.org"}, NotifyMail: store.ScheduleMail{
		Success: true, Subject: "URGENT {{ .notebook.name }}", Text: "{{ range .run.cells }}{{ .path }}={{ .status }} {{ .rows }}{{ end }} dry={{ .inputs.dry_run }} {{ .time }} {{ .run.error }}",
		SuccessSubject: "ok {{ .schedule.name | upper }}",
	}}
	save := func(user *store.User, id string, req notebookScheduleRequest, code int) string {
		t.Helper()
		method := "POST"
		if id != "" {
			method = "PUT"
		}
		w := scheduleHTTP(t, env, user, method, id, req, env.srv.saveNotebookSchedule)
		if w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
		var v store.NotebookSchedule
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		return v.ID
	}
	bad := req
	bad.NotifyMail.Text = "{{ .run.typo }}"
	save(env.alice, "", bad, 400)
	bad = req
	bad.NotifyEmails = nil
	save(env.alice, "", bad, 400)
	// Own words go only where an administrator allows them.
	bad.NotifyEmails = []string{"x@elsewhere.com"}
	save(env.alice, "", bad, 403)
	id := save(env.alice, "", req, 201)

	run := func() {
		t.Helper()
		v, err := env.st.GetNotebookSchedule(ctx, id)
		if err != nil || v.NotifyMail != req.NotifyMail {
			t.Fatal(v, err)
		}
		r, err := env.srv.startScheduledRun(ctx, v)
		if err != nil {
			t.Fatal(err)
		}
		waitRun(t, env, r.ID)
	}
	run()
	if m := take(); m.Subject != "ok NIGHTLY" || len(m.To) != 1 || !strings.Contains(m.Text, "completed") {
		t.Fatalf("%+v", m)
	}
	req.Inputs = map[string]any{"dry_run": false}
	save(env.alice, id, req, 200)
	run()
	if m := take(); m.Subject != "URGENT job" || len(m.To) != 2 || !strings.Contains(m.Text, "one=failed 0 dry=false") || !strings.Contains(m.Text, "JST") || strings.Contains(m.Text, "missing") {
		t.Fatalf("%+v", m)
	}

	// A template that fails with the run at hand still reports it.
	f := scheduleNotice(&store.NotebookSchedule{Name: "s", NotebookName: "n", NotifyMail: store.ScheduleMail{Text: "{{ (index .run.cells 0).path }}"}}, notebookResult{Status: "not_started", Error: "why"})
	if _, text, _ := f.message(ctx); !strings.Contains(text, "why") || !strings.Contains(text, "template") {
		t.Fatal(text)
	}

	test := func(user *store.User, body map[string]any, code int) {
		t.Helper()
		if w := scheduleHTTP(t, env, user, "POST", "", body, env.srv.testScheduleMail); w.Code != code {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	form := map[string]any{"notebook_id": n.ID, "name": "nightly", "notify_emails": []string{"a@team.org"}, "notify_mail": req.NotifyMail}
	test(env.alice, form, 204)
	if m := take(); m.Subject != "URGENT job" || len(m.To) != 1 {
		t.Fatalf("%+v", m)
	}
	form["notify_mail"] = store.ScheduleMail{HTML: true, Text: "<b>{{ .schedule.name }}</b>"}
	form["name"] = "a<i>"
	test(env.alice, form, 204)
	if m := take(); m.HTML != "<b>a&lt;i&gt;</b>" || !strings.Contains(m.Text, "Schedule: a<i>") {
		t.Fatalf("%+v", m)
	}
	form["name"], form["notify_mail"] = "nightly", req.NotifyMail
	form["success"] = true
	test(env.alice, form, 204)
	if m := take(); m.Subject != "ok NIGHTLY" {
		t.Fatalf("%+v", m)
	}
	form["notify_emails"] = []string{"x@elsewhere.com"}
	test(env.alice, form, 403)
	if len(sent) != 0 {
		t.Fatal("more emails were sent")
	}
}

func TestMailHasTextAndHTML(t *testing.T) {
	raw, err := mimeMessage(&mail.Address{Address: "dp@example.com"}, mailMessage{to: []string{"a@example.com"}, subject: "x", text: "düz", html: "<b>kalın</b>", files: []mailFile{{name: "a.txt", contentType: "text/plain", content: []byte("ek")}}})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	var walk func(kind string, r io.Reader)
	walk = func(kind string, r io.Reader) {
		media, params, err := mime.ParseMediaType(kind)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(media, "multipart/") {
			b, _ := io.ReadAll(r)
			got = append(got, media+"="+strings.TrimSpace(string(b)))
			return
		}
		for parts := multipart.NewReader(r, params["boundary"]); ; {
			p, err := parts.NextPart()
			if err == io.EOF {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			walk(p.Header.Get("Content-Type"), p)
		}
	}
	walk(msg.Header.Get("Content-Type"), msg.Body)
	if want := "text/plain=düz|text/html=<b>kalın</b>|text/plain=ZWs="; strings.Join(got, "|") != want {
		t.Fatal(got)
	}
}
