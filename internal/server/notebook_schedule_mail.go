package server

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

// A schedule may word its own emails, in templates that read mailValues.

const (
	maxMailSubject = 1000
	maxMailText    = 64 << 10
)

// customMail reports a schedule that words an email itself.
func customMail(m store.ScheduleMail) bool {
	return m.Subject+m.Text+m.SuccessSubject+m.SuccessText != ""
}

// mailValues is what the templates of a schedule's emails read. Like the
// standard email it holds no SQL, rows or database errors.
func (f *failureNotice) mailValues() map[string]any {
	cells := make([]any, len(f.Run.Cells))
	for i, c := range f.Run.Cells {
		requests, failed := 0, 0
		if c.HTTP != nil {
			requests, failed = c.HTTP.Requests, c.HTTP.Failed
		}
		cells[i] = map[string]any{
			"path": c.Path, "connection": c.Connection, "status": c.Status, "error": c.Error, "rows": c.Rows,
			"duration_ms": c.DurationMS, "called_by": c.CalledBy, "requests": requests, "failed_requests": failed,
		}
	}
	at := f.Time
	if t, err := time.Parse(time.RFC3339, f.Time); err == nil {
		at = t.In(cronZone(f.cron)).Format("2006-01-02 15:04:05 MST")
	}
	return map[string]any{
		"ok": f.completed(), "time": at, "url": f.URL, "instance": f.Instance, "run_as": f.RunAs, "inputs": f.inputs, "attempts": max(1, f.attempts),
		"schedule": map[string]any{"name": f.Schedule.Name, "cron": f.cron},
		"notebook": map[string]any{"name": f.Notebook.Name, "path": f.Notebook.Path},
		"run":      map[string]any{"id": f.Run.ID, "status": f.Run.Status, "error": f.Run.Error, "duration_ms": f.Run.DurationMS, "cells": cells},
	}
}

// cronZone is the time zone a schedule counts in.
func cronZone(spec string) *time.Location {
	first, _, _ := strings.Cut(strings.Join(strings.Fields(spec), " "), " ")
	if key, name, ok := strings.Cut(first, "="); ok && (key == "CRON_TZ" || key == "TZ") {
		if zone, err := time.LoadLocation(name); err == nil {
			return zone
		}
	}
	return time.Local
}

// words gives the subject and text of the email. With html the text is the
// standard one, for readers that show no HTML.
func (f *failureNotice) words(ctx context.Context, strict bool) (subject, text, html string, err error) {
	subjectTemplate, textTemplate := f.mail.Subject, f.mail.Text
	if f.completed() {
		subjectTemplate, textTemplate = f.mail.SuccessSubject, f.mail.SuccessText
	}
	subject, text = "[dataport] "+f.Text, f.body()
	values := f.mailValues()
	if subjectTemplate != "" {
		s, err := notebook.RenderText(ctx, subjectTemplate, values, strict)
		if err != nil {
			return "", "", "", errors.New("email subject: " + err.Error())
		}
		if strings.TrimSpace(s) != "" {
			subject = s
		}
	}
	if textTemplate != "" {
		render := notebook.RenderText
		if f.mail.HTML {
			render = notebook.RenderHTML
		}
		s, err := render(ctx, textTemplate, values, strict)
		if err != nil {
			return "", "", "", errors.New("email text: " + err.Error())
		}
		switch {
		case strings.TrimSpace(s) == "":
		case f.mail.HTML:
			html = s
		default:
			text = s
		}
	}
	return mailSubject(subject), text, html, nil
}

// message words the email; a template that fails must not lose the report.
func (f *failureNotice) message(ctx context.Context) (subject, text, html string) {
	subject, text, html, err := f.words(ctx, false)
	if err != nil {
		slog.Warn("email template of a notebook schedule", "schedule", f.Schedule.ID, "error", err)
		return mailSubject("[dataport] " + f.Text), f.body() + "\nThe email template of this schedule failed, so this is the standard text.\n", ""
	}
	return subject, text, html
}

// checkScheduleMail refuses templates that do not work with a run of doc.
func checkScheduleMail(ctx context.Context, v store.NotebookSchedule, doc notebook.Document) error {
	m := v.NotifyMail
	if len(m.Subject) > maxMailSubject || len(m.SuccessSubject) > maxMailSubject || len(m.Text) > maxMailText || len(m.SuccessText) > maxMailText {
		return refuse(http.StatusBadRequest, "the email template is too long")
	}
	for _, success := range []bool{false, true} {
		f := sampleNotice(&v, doc, success)
		if _, _, _, err := f.words(ctx, true); err != nil {
			return refuse(http.StatusBadRequest, err.Error())
		}
	}
	return nil
}

// mayWordMail refuses a user's own text to recipients no administrator
// chose, as for the emails of programs: it goes out under the server's name.
func (s *Server) mayWordMail(ctx context.Context, user *store.User, to []string) error {
	if user.IsAdmin() {
		return nil
	}
	cfg, err := s.notificationConfig(ctx)
	if err != nil {
		return err
	}
	for _, a := range to {
		if !emailAllowed(cfg.ProgramTo, a) && !emailAllowed(cfg.To, a) {
			return refuse(http.StatusForbidden, a+" gets only the standard email: your own text goes to recipients an administrator allows for programs")
		}
	}
	return nil
}

// sampleNotice is a run of doc made up for checks and test emails.
func sampleNotice(v *store.NotebookSchedule, doc notebook.Document, success bool) failureNotice {
	run := notebookResult{ID: "test", Status: "completed", DurationMS: 1500, Cells: []notebookCellResult{}}
	plan, err := doc.Plan("", true)
	if err != nil {
		plan = doc.Cells
	}
	for _, c := range plan {
		run.Cells = append(run.Cells, notebookCellResult{Path: c.Path, Connection: "example", Status: "completed", Rows: 100, DurationMS: 500})
	}
	if !success {
		run.Status, run.Error = "failed", "this is a test, nothing failed"
		if len(run.Cells) > 0 {
			last := &run.Cells[len(run.Cells)-1]
			last.Status, last.Error, last.Rows = "failed", "this is a test, nothing failed", 0
		}
	}
	f := scheduleNotice(v, run)
	examples := map[string]any{"string": "text", "number": 1.0, "boolean": true}
	f.inputs = maps.Clone(v.Inputs)
	if f.inputs == nil {
		f.inputs = map[string]any{}
	}
	if in, err := doc.Inputs(v.Inputs); err == nil {
		f.inputs = in
	}
	for _, p := range doc.Parameters {
		if f.inputs[p.Name] == nil {
			f.inputs[p.Name] = examples[p.Type]
		}
	}
	return f
}

// testScheduleMail sends the email of a schedule as it stands in the form,
// saved or not, about a run that did not happen.
func (s *Server) testScheduleMail(w http.ResponseWriter, r *http.Request) {
	var req struct {
		notebookScheduleRequest
		Success bool `json:"success"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), notifyTimeout)
	defer cancel()
	user := currentUser(r)
	n, err := s.lookupNotebook(ctx, user, req.NotebookID, "run", "")
	if err != nil {
		var denied *notebookPermissionError
		if errors.As(err, &denied) {
			err = refuse(http.StatusForbidden, denied.Error())
		}
		writeNotebookError(w, err)
		return
	}
	if _, err = s.sampleMail(ctx, user, n, req.notebookScheduleRequest, req.Success, true); err != nil {
		writeNotebookError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sampleMail words the email of a schedule about a run that did not happen
// and, with send, sends it to the schedule's recipients.
func (s *Server) sampleMail(ctx context.Context, user *store.User, n *store.Notebook, req notebookScheduleRequest, success, send bool) (mailMessage, error) {
	to, err := checkEmails(req.NotifyEmails)
	if err != nil {
		return mailMessage{}, refuse(http.StatusBadRequest, err.Error())
	}
	v := store.NotebookSchedule{Name: strings.TrimSpace(req.Name), CronSpec: req.CronSpec, NotebookID: n.ID, NotebookName: n.Name, NotebookPath: n.Path,
		Username: user.Username, Inputs: req.Inputs, NotifyEmails: to, NotifyMail: req.NotifyMail}
	doc := scheduledDocument(n, req.Published)
	if customMail(v.NotifyMail) {
		if err := s.mayWordMail(ctx, user, to); err != nil {
			return mailMessage{}, err
		}
		if err := checkScheduleMail(ctx, v, doc); err != nil {
			return mailMessage{}, err
		}
	}
	f := sampleNotice(&v, doc, success)
	f.URL = s.externalURL()
	f.Instance = instanceName(f.URL)
	m := mailMessage{to: to}
	m.subject, m.text, m.html = f.message(ctx)
	if !send {
		return m, nil
	}
	if len(to) == 0 {
		return m, refuse(http.StatusBadRequest, "enter who gets the email")
	}
	cfg, err := s.notificationConfig(ctx)
	if err != nil {
		return m, err
	}
	if cfg.Mail == "" {
		return m, refuse(http.StatusBadRequest, "email is not set up; an administrator does under Server limits → Notifications")
	}
	err = s.sendFailureMail(ctx, cfg, to, f)
	slog.Info("test email of a notebook schedule", "notebook", n.ID, "user", user.ID, "recipients", len(to), "error", err)
	if err != nil {
		return m, refuse(http.StatusBadGateway, "the email was not sent: "+err.Error())
	}
	return m, nil
}

// scheduledDocument is what a schedule runs, or would once published.
func scheduledDocument(n *store.Notebook, published bool) notebook.Document {
	if published && n.Published != nil {
		return *n.Published
	}
	return n.Document
}

// mailChanged reports a save that needs its emails checked again.
func mailChanged(v *store.NotebookSchedule, notebookID string, mail store.ScheduleMail, to []string) bool {
	return v.ID == "" || v.NotebookID != notebookID || v.NotifyMail != mail || !slices.Equal(v.NotifyEmails, to)
}
