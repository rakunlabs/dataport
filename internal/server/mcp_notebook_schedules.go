package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rakunlabs/dataport/internal/notebook"
	"github.com/rakunlabs/dataport/internal/store"
)

// A schedule runs as its user in dataport, past the agent policy and
// without anyone to confirm a write. So an agent turns one on, or changes
// what one runs, only with the user's confirmation.

type mcpSchedule struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Notebook     string          `json:"notebook" jsonschema:"notebook path"`
	Cron         string          `json:"cron"`
	Enabled      bool            `json:"enabled"`
	Published    bool            `json:"published" jsonschema:"runs the published version; otherwise the saved draft"`
	Inputs       map[string]any  `json:"inputs"`
	NotifyEmails []string        `json:"notify_emails,omitempty"`
	Mail         mcpScheduleMail `json:"mail"`
	EveryRow     bool            `json:"allow_every_row,omitempty" jsonschema:"its runs may change or delete every row of a table"`
	AlertAfter   int             `json:"alert_after_hours,omitempty" jsonschema:"tells when no run completed for this many hours"`
	LastSuccess  int64           `json:"last_success_at,omitempty" jsonschema:"when a run last completed, Unix ms"`
	Overdue      bool            `json:"overdue,omitempty" jsonschema:"no run completed for alert_after_hours"`
	Retries      int             `json:"retries,omitempty" jsonschema:"how often a failed run is tried again"`
	RetryMinutes int             `json:"retry_minutes,omitempty"`
	RetryAt      int64           `json:"retry_at,omitempty" jsonschema:"when the next attempt after a failure is due, Unix ms"`
	User         string          `json:"user,omitempty" jsonschema:"whose schedule it is"`
	RunAs        string          `json:"run_as,omitempty" jsonschema:"service user it runs as; only an administrator changes such a schedule, in dataport"`
	NextRun      int64           `json:"next_run,omitempty" jsonschema:"Unix ms; absent when off"`
	NextRuns     []string        `json:"next_runs" jsonschema:"the next five times of the cron expression in its time zone, also when off; check them against what the user asked for"`
	LastRunID    string          `json:"last_run_id,omitempty" jsonschema:"see dataport_notebook_runs"`
	LastRunAt    int64           `json:"last_run_at,omitempty"`
	LastStatus   string          `json:"last_status,omitempty"`
	LastError    string          `json:"last_error,omitempty" jsonschema:"why the last run did not start, or a time was skipped"`
}

type mcpScheduleMail struct {
	Success        bool   `json:"success,omitempty" jsonschema:"email notify_emails about completed runs too"`
	Subject        string `json:"subject,omitempty" jsonschema:"Go template for the subject when a run fails; empty for the standard one"`
	Text           string `json:"text,omitempty" jsonschema:"Go template for the text when a run fails. Values: .ok, .attempts, .instance, .schedule.name, .schedule.cron, .notebook.name, .notebook.path, .run_as, .time, .url, .inputs.NAME, .run.id, .run.status, .run.error, .run.duration_ms and the list .run.cells with path, connection, status, error, rows, duration_ms, requests, failed_requests, called_by. {{ if }}, {{ range }} and the functions of SQL templates work; an unknown name is refused when saving. The notebook guide has an example"`
	SuccessSubject string `json:"success_subject,omitempty" jsonschema:"subject for a completed run"`
	SuccessText    string `json:"success_text,omitempty" jsonschema:"text for a completed run"`
	HTML           bool   `json:"html,omitempty" jsonschema:"text and success_text are HTML; printed values are escaped"`
}

type listSchedulesIn struct {
	Notebook string `json:"notebook,omitempty" jsonschema:"notebook id or path; omit for the schedules of every notebook"`
	All      bool   `json:"all,omitempty" jsonschema:"administrators only: the schedules of every user, to look at"`
}

type listSchedulesOut struct {
	Schedules []mcpSchedule `json:"schedules"`
}

type saveScheduleIn struct {
	Schedule     string           `json:"schedule,omitempty" jsonschema:"id of the schedule to change; omit to create one. What you leave out stays as it is"`
	Notebook     string           `json:"notebook,omitempty" jsonschema:"notebook id or path; required for a new schedule"`
	Name         string           `json:"name,omitempty" jsonschema:"required for a new schedule"`
	Cron         string           `json:"cron,omitempty" jsonschema:"five fields such as 0 6 * * *, or @hourly; put CRON_TZ=Europe/Istanbul in front for a time zone, else the server's counts. At least a minute apart"`
	Enabled      *bool            `json:"enabled,omitempty" jsonschema:"default true. Turned on, the user is asked to confirm; turned off, the user can turn it on in dataport"`
	Published    *bool            `json:"published,omitempty" jsonschema:"run the published version (default) rather than the saved draft"`
	Inputs       map[string]any   `json:"inputs,omitempty" jsonschema:"values of the notebook parameters"`
	NotifyEmails []string         `json:"notify_emails,omitempty" jsonschema:"who else is told by email when a run fails"`
	Mail         *mcpScheduleMail `json:"mail,omitempty" jsonschema:"wording of the emails; replaces all of it. Try it with dataport_notebook_schedule_mail. Recipients of own wording must be allowed by an administrator"`
	EveryRow     *bool            `json:"allow_every_row,omitempty" jsonschema:"let its runs empty tables (transfer with wipe, UPDATE or DELETE without WHERE); the user confirms"`
	Retries      *int             `json:"retries,omitempty" jsonschema:"try a failed run again up to this often, 0-10; default 0. The whole notebook runs again, so only when repeating its writes does no harm"`
	RetryMinutes *int             `json:"retry_minutes,omitempty" jsonschema:"minutes before the next attempt, 1-1440; default 5"`
	AlertAfter   *int             `json:"alert_after_hours,omitempty" jsonschema:"tell by email or webhook when no run completed for this many hours, also when none started; 0 turns it off. It must exceed the longest pause of the cron expression, as 73 for weekdays"`
}

type scheduleMailIn struct {
	Schedule string           `json:"schedule" jsonschema:"schedule id, from dataport_list_notebook_schedules"`
	Mail     *mcpScheduleMail `json:"mail,omitempty" jsonschema:"wording to try without saving it; omit for the saved one"`
	Success  bool             `json:"success,omitempty" jsonschema:"the email of a completed run rather than of a failed one"`
	Send     bool             `json:"send,omitempty" jsonschema:"also send it to notify_emails; the user confirms"`
}

type scheduleMailOut struct {
	To      []string `json:"to"`
	Subject string   `json:"subject"`
	Text    string   `json:"text"`
	HTML    string   `json:"html,omitempty"`
	Sent    bool     `json:"sent"`
}

type scheduleRef struct {
	Schedule string `json:"schedule" jsonschema:"schedule id, from dataport_list_notebook_schedules"`
}

type deleteScheduleOut struct {
	Deleted string `json:"deleted"`
}

func toMCPSchedule(v *store.NotebookSchedule) mcpSchedule {
	return mcpSchedule{
		ID: v.ID, Name: v.Name, Notebook: v.NotebookPath, Cron: v.CronSpec, Enabled: v.Enabled, Published: v.Published, Inputs: v.Inputs,
		NotifyEmails: v.NotifyEmails, RunAs: v.RunAsName, EveryRow: v.AllowEveryRow, Mail: mcpScheduleMail(v.NotifyMail), NextRun: scheduleView(v).NextRun, NextRuns: nextRuns(v.CronSpec),
		LastRunID: v.LastRunID, LastRunAt: v.LastRunAt, LastStatus: v.LastRunStatus, LastError: v.LastError,
		Retries: v.Retries, RetryMinutes: v.RetryMinutes, RetryAt: v.RetryAt, User: v.Username,
		AlertAfter: v.AlertAfterHours, LastSuccess: v.LastSuccessAt, Overdue: v.Overdue,
	}
}

func (s *Server) registerScheduleReadTools(server *mcp.Server) {
	closed := false

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "list_notebook_schedules",
		Annotations: &mcp.ToolAnnotations{Title: "List notebook schedules", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
		Description: "List the user's own notebook schedules: cron expression, inputs, next run and how the last run went. " +
			"To see why a run failed, call " + mcpToolPrefix + "notebook_runs with its last_run_id.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in listSchedulesIn) (*mcp.CallToolResult, listSchedulesOut, error) {
		caller, err := callerOf(req)
		if err != nil {
			return nil, listSchedulesOut{}, err
		}

		if !s.notebooksAllowed(ctx, caller.user) {
			return nil, listSchedulesOut{}, errNotebooksOff
		}

		only := ""

		if in.Notebook != "" {
			_, n, err := s.mcpNotebook(ctx, req, in.Notebook, "view")
			if err != nil {
				return nil, listSchedulesOut{}, err
			}

			only = n.ID
		}

		userID := caller.user.ID
		if in.All {
			if !caller.user.IsAdmin() {
				return nil, listSchedulesOut{}, errors.New("only an administrator sees the schedules of every user")
			}

			userID = ""
		}

		list, err := s.store.ListNotebookSchedules(ctx, userID)
		if err != nil {
			return nil, listSchedulesOut{}, err
		}

		out := listSchedulesOut{Schedules: []mcpSchedule{}}

		for _, v := range list {
			if only != "" && v.NotebookID != only {
				continue
			}

			if caller.scope != "" {
				n, err := s.store.GetNotebook(ctx, caller.user, v.NotebookID, false)
				if err != nil || !notebookInScope(n, caller.scope) {
					continue
				}
			}

			out.Schedules = append(out.Schedules, toMCPSchedule(v))
		}

		return nil, out, nil
	})
}

func (s *Server) registerScheduleWriteTools(server *mcp.Server) {
	open, destructive, notDestructive := true, true, false

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "save_notebook_schedule",
		Annotations: &mcp.ToolAnnotations{Title: "Schedule a notebook", DestructiveHint: &notDestructive, OpenWorldHint: &open},
		Description: "Run a notebook on a cron schedule as the user, or change one of the user's schedules. Only when the user asked for it. " +
			"Nobody confirms writes of a scheduled run: production databases and APIs are only written where an administrator allows schedules to on the connection. " +
			"Publish the notebook first. It also sets who is emailed about failed or completed runs and how those emails are worded. The user is asked to confirm a schedule that is turned on.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in saveScheduleIn) (*mcp.CallToolResult, mcpSchedule, error) {
		out, err := s.mcpSaveSchedule(ctx, req, in)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "run_notebook_schedule",
		Annotations: &mcp.ToolAnnotations{Title: "Run a schedule now", OpenWorldHint: &open},
		Description: "Run one of the user's schedules now, exactly as its cron time would, in the background; it is the way to try a schedule. " +
			"The user confirms one that writes. Follow it with " + mcpToolPrefix + "notebook_runs and last_run_id.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scheduleRef) (*mcp.CallToolResult, mcpSchedule, error) {
		out, err := s.mcpRunSchedule(ctx, req, in.Schedule)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "notebook_schedule_mail",
		Annotations: &mcp.ToolAnnotations{Title: "Try the email of a schedule", OpenWorldHint: &open},
		Description: "Show the email a schedule sends, worded for a made-up run, or send it as a test.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scheduleMailIn) (*mcp.CallToolResult, scheduleMailOut, error) {
		out, err := s.mcpScheduleMail(ctx, req, in)

		return nil, out, err
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        mcpToolPrefix + "delete_notebook_schedule",
		Annotations: &mcp.ToolAnnotations{Title: "Delete a notebook schedule", DestructiveHint: &destructive, OpenWorldHint: &notDestructive},
		Description: "Delete one of the user's notebook schedules; the notebook and its run history stay. Only when the user asked for it.",
	}, func(ctx context.Context, req *mcp.CallToolRequest, in scheduleRef) (*mcp.CallToolResult, deleteScheduleOut, error) {
		_, v, err := s.mcpOwnSchedule(ctx, req, in.Schedule)
		if err != nil {
			return nil, deleteScheduleOut{}, err
		}

		if err := s.store.DeleteNotebookSchedule(ctx, v.ID); err != nil {
			return nil, deleteScheduleOut{}, err
		}

		return nil, deleteScheduleOut{Deleted: v.ID}, nil
	})
}

// mcpOwnSchedule returns a schedule the caller may change: their own, of a
// notebook their token reaches, and not one of a service user.
func (s *Server) mcpOwnSchedule(ctx context.Context, req *mcp.CallToolRequest, id string) (*mcpCaller, *store.NotebookSchedule, error) {
	caller, err := callerOf(req)
	if err != nil {
		return nil, nil, err
	}

	if caller.token.ReadOnly {
		return nil, nil, errMCPReadOnlyToken
	}

	v, err := s.store.GetNotebookSchedule(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && v.UserID != caller.user.ID {
		return nil, nil, fmt.Errorf("unknown schedule %q; call dataport_list_notebook_schedules", id)
	}

	if err != nil {
		return nil, nil, err
	}

	if v.RunAs != "" {
		return nil, nil, errors.New("this schedule runs as a service user; an administrator changes it in dataport")
	}

	if _, _, err := s.mcpNotebook(ctx, req, v.NotebookID, "view"); err != nil {
		return nil, nil, err
	}

	return caller, v, nil
}

// scheduleRequest is a saved schedule as a save would ask for it.
func scheduleRequest(v *store.NotebookSchedule) notebookScheduleRequest {
	return notebookScheduleRequest{
		NotebookID: v.NotebookID, Name: v.Name, CronSpec: v.CronSpec, Enabled: v.Enabled, Published: v.Published, Inputs: v.Inputs,
		NotifyEmails: v.NotifyEmails, NotifyMail: v.NotifyMail, AllowEveryRow: v.AllowEveryRow, Retries: v.Retries, RetryMinutes: v.RetryMinutes,
		AlertAfterHours: v.AlertAfterHours,
	}
}

func (s *Server) mcpRunSchedule(ctx context.Context, req *mcp.CallToolRequest, id string) (mcpSchedule, error) {
	caller, v, err := s.mcpOwnSchedule(ctx, req, id)
	if err != nil {
		return mcpSchedule{}, err
	}

	_, n, err := s.mcpNotebook(ctx, req, v.NotebookID, "run")
	if err != nil {
		return mcpSchedule{}, err
	}

	want := scheduleRequest(v)

	doc, version, err := s.checkAgentSchedule(ctx, caller, n, want)
	if err != nil {
		return mcpSchedule{}, err
	}

	if writes := shownWrites(doc); writes != "" {
		if !canElicit(req) {
			return mcpSchedule{}, errors.New("this schedule writes, so running it needs the user's confirmation, which this MCP client cannot ask for. Let the user run it in dataport, under Notebooks, Schedules")
		}

		msg := fmt.Sprintf("Run the schedule %q of notebook %q (version %d) now?", v.Name, n.Name, version)
		if err := elicitConfirmation(ctx, req, msg+scheduleTerms(want)+s.productionWrites(ctx, caller.user, doc)+writes, "Run it now"); err != nil {
			return mcpSchedule{}, err
		}
	}

	if err := s.runScheduleNow(ctx, v); err != nil {
		return mcpSchedule{}, mcpNotebookError(err)
	}

	saved, err := s.store.GetNotebookSchedule(ctx, v.ID)
	if err != nil {
		return mcpSchedule{}, err
	}

	return toMCPSchedule(saved), nil
}

func (s *Server) mcpScheduleMail(ctx context.Context, req *mcp.CallToolRequest, in scheduleMailIn) (scheduleMailOut, error) {
	caller, v, err := s.mcpOwnSchedule(ctx, req, in.Schedule)
	if err != nil {
		return scheduleMailOut{}, err
	}

	_, n, err := s.mcpNotebook(ctx, req, v.NotebookID, "run")
	if err != nil {
		return scheduleMailOut{}, err
	}

	want := scheduleRequest(v)
	if in.Mail != nil {
		want.NotifyMail = store.ScheduleMail(*in.Mail)
	}

	m, err := s.sampleMail(ctx, caller.user, n, want, in.Success, false)
	if err != nil {
		return scheduleMailOut{}, mcpNotebookError(err)
	}

	out := scheduleMailOut{To: m.to, Subject: m.subject, Text: m.text, HTML: m.html}
	if !in.Send {
		return out, nil
	}

	msg := fmt.Sprintf("Send this test email to %s?\n\n%s\n\n%s", strings.Join(m.to, ", "), m.subject, cut(cmpOr(m.html, m.text), 4000))
	if err := elicitConfirmation(ctx, req, msg, "Send the email"); err != nil {
		return scheduleMailOut{}, err
	}

	if _, err := s.sampleMail(ctx, caller.user, n, want, in.Success, true); err != nil {
		return scheduleMailOut{}, mcpNotebookError(err)
	}

	out.Sent = true

	return out, nil
}

// cut shortens a text for a question.
func cut(s string, most int) string {
	if len(s) <= most {
		return s
	}

	return strings.ToValidUTF8(s[:most], "") + "\n…"
}

func (s *Server) mcpSaveSchedule(ctx context.Context, req *mcp.CallToolRequest, in saveScheduleIn) (mcpSchedule, error) {
	caller, err := callerOf(req)
	if err != nil {
		return mcpSchedule{}, err
	}

	if caller.token.ReadOnly {
		return mcpSchedule{}, errMCPReadOnlyToken
	}

	v := &store.NotebookSchedule{UserID: caller.user.ID, Enabled: true, Published: true}
	if in.Schedule != "" {
		if _, v, err = s.mcpOwnSchedule(ctx, req, in.Schedule); err != nil {
			return mcpSchedule{}, err
		}
	}

	want := scheduleRequest(v)
	if in.Notebook != "" {
		want.NotebookID = in.Notebook
	}

	if in.Name != "" {
		want.Name = in.Name
	}

	if in.Cron != "" {
		want.CronSpec = in.Cron
	}

	if in.Enabled != nil {
		want.Enabled = *in.Enabled
	}

	if in.Published != nil {
		want.Published = *in.Published
	}

	if in.Inputs != nil {
		want.Inputs = in.Inputs
	}

	if in.NotifyEmails != nil {
		want.NotifyEmails = in.NotifyEmails
	}

	if in.Mail != nil {
		want.NotifyMail = store.ScheduleMail(*in.Mail)
	}

	_, n, err := s.mcpNotebook(ctx, req, want.NotebookID, "run")
	if err != nil {
		return mcpSchedule{}, err
	}

	// The permission was given for the notebook it had.
	if n.ID != v.NotebookID {
		want.AllowEveryRow = false
	}

	want.NotebookID = n.ID

	if in.EveryRow != nil {
		want.AllowEveryRow = *in.EveryRow
	}

	if in.Retries != nil {
		want.Retries = *in.Retries
	}

	if in.RetryMinutes != nil {
		want.RetryMinutes = *in.RetryMinutes
	}

	if in.AlertAfter != nil {
		want.AlertAfterHours = *in.AlertAfter
	}

	// Turned off or not, the permission to empty tables is the user's.
	if want.Enabled || want.AllowEveryRow && (!v.AllowEveryRow || n.ID != v.NotebookID) {
		if err := s.confirmSchedule(ctx, req, caller, n, want); err != nil {
			return mcpSchedule{}, err
		}
	}

	saved, err := s.storeNotebookSchedule(ctx, caller.user, v, want)
	if err != nil {
		return mcpSchedule{}, mcpNotebookError(err)
	}

	return toMCPSchedule(saved), nil
}

// checkAgentSchedule refuses a schedule whose runs would be refused, or do
// what the agent may not do itself. It gives what the schedule runs.
func (s *Server) checkAgentSchedule(ctx context.Context, caller *mcpCaller, n *store.Notebook, want notebookScheduleRequest) (notebook.Document, int, error) {
	doc, version := n.Document, n.Version

	if want.Published {
		if n.Published == nil {
			return doc, 0, fmt.Errorf("notebook %q is not published; publish it first", n.Path)
		}

		doc, version = *n.Published, n.PublishedVersion
	}

	if _, err := doc.Inputs(want.Inputs); err != nil {
		return doc, 0, err
	}

	plan, err := doc.Plan("", true)
	if err != nil {
		return doc, 0, err
	}

	if len(plan) == 0 {
		return doc, 0, errors.New("the notebook has no cells that run with it")
	}

	policy := runPolicy{caller: caller, noProductionWrites: true, scheduled: true, allowEveryRow: want.AllowEveryRow, source: "schedule"}

	for _, c := range plan {
		if _, err := s.cellAccess(ctx, caller.user, c, policy, false); err != nil {
			return doc, 0, mcpNotebookError(err)
		}
	}

	if err := s.programAccess(ctx, caller.user, doc, plan, notebookRunRequest{Background: true}, policy); err != nil {
		return doc, 0, mcpNotebookError(err)
	}

	return doc, version, nil
}

// confirmSchedule has the user confirm a schedule the agent may save.
func (s *Server) confirmSchedule(ctx context.Context, req *mcp.CallToolRequest, caller *mcpCaller, n *store.Notebook, want notebookScheduleRequest) error {
	if _, err := parseDocSchedule(strings.TrimSpace(want.CronSpec)); err != nil {
		return err
	}

	doc, version, err := s.checkAgentSchedule(ctx, caller, n, want)
	if err != nil {
		return err
	}

	if !canElicit(req) {
		return errors.New("turning a schedule on, or letting it empty tables, needs the user's confirmation, which this MCP client cannot ask for. " +
			"Save it with enabled false and without allow_every_row, and let the user do that in dataport, under Notebooks, Schedules")
	}

	msg := fmt.Sprintf("Run notebook %q (version %d) on the schedule %q as %s, without asking again?", n.Name, version, want.CronSpec, caller.user.Username)
	if runs := nextRuns(want.CronSpec); len(runs) > 0 {
		msg += "\n\nnext runs: " + strings.Join(runs, ", ")
	}

	title := "Turn the schedule on"

	if !want.Enabled {
		msg += "\n\nit is saved turned off"
		title = "Save the schedule"
	}

	return elicitConfirmation(ctx, req, msg+scheduleTerms(want)+s.productionWrites(ctx, caller.user, doc)+shownWrites(doc), title)
}

// scheduleTerms tells what a schedule may do, for a question.
func scheduleTerms(want notebookScheduleRequest) string {
	msg := ""
	if len(want.Inputs) > 0 {
		inputs, _ := json.Marshal(want.Inputs)
		msg += "\n\ninputs: " + string(inputs)
	}

	if len(want.NotifyEmails) > 0 {
		msg += "\n\nfailures are emailed to: " + strings.Join(want.NotifyEmails, ", ")
	}

	if want.NotifyMail.Success {
		msg += "\n\ncompleted runs are emailed too"
	}

	if customMail(want.NotifyMail) {
		mail, _ := json.Marshal(want.NotifyMail)

		msg += "\n\nemail templates: " + cut(string(mail), 2000)
	}

	if want.AllowEveryRow {
		msg += "\n\nit may change or delete every row of a table"
	}

	if want.Retries > 0 {
		msg += fmt.Sprintf("\n\na failed run is tried again, up to %d times", want.Retries)
	}

	return msg
}

// confirmScheduledChange has the user confirm that doc takes the place of
// what turned-on schedules run, when it writes: the published version, or
// the draft. The same goes for an endpoint that writes where others ask. Service users run only what an administrator approved.
func (s *Server) confirmScheduledChange(ctx context.Context, req *mcp.CallToolRequest, user *store.User, n *store.Notebook, doc notebook.Document, published bool) error {
	// An invalid document is refused when it is saved, without a question.
	if shownWrites(doc) == "" || doc.Validate() != nil {
		return nil
	}

	list, err := s.store.ListNotebookSchedules(ctx, "")
	if err != nil {
		return err
	}

	who, title := "", "Change what the schedule runs"

	if slices.ContainsFunc(list, func(v *store.NotebookSchedule) bool {
		return v.NotebookID == n.ID && v.Enabled && v.Published == published && v.RunAs == ""
	}) {
		who = "A schedule"
	} else if published && s.endpointMayWrite(ctx, user, doc) {
		who, title = "The published endpoint", "Publish it"
	}

	if who == "" {
		return nil
	}

	if !canElicit(req) {
		return fmt.Errorf(strings.ToLower(who[:1])+who[1:]+" runs notebook %q without asking anyone, so this change needs the user's confirmation, which this MCP client cannot ask for. "+
			"Let the user make it in dataport, or save a copy under another path", n.Path)
	}

	return elicitConfirmation(ctx, req, fmt.Sprintf(who+" runs notebook %q without asking anyone. Let it run this new version?%s%s", n.Name, s.productionWrites(ctx, user, doc), shownWrites(doc)), title)
}

// writeTargets gives the connections a document writes to, by cell.
func (s *Server) writeTargets(ctx context.Context, user *store.User, doc notebook.Document, fn func(notebook.Cell, *store.Connection)) {
	for _, c := range doc.Cells {
		if !c.Write || !c.Enabled || c.Program != nil {
			continue
		}

		id := c.ConnectionID

		switch {
		case c.Sink != nil:
			id = c.Sink.ConnectionID
		case c.Transfer != nil:
			id = c.Transfer.ConnectionID
		}

		if g, err := s.store.GetGrant(ctx, user, id); err == nil {
			fn(c, g.Connection)
		}
	}
}

// endpointMayWrite reports a document that writes to a connection whose
// admin lets published endpoints do so without a confirmation.
func (s *Server) endpointMayWrite(ctx context.Context, user *store.User, doc notebook.Document) bool {
	found := false

	s.writeTargets(ctx, user, doc, func(_ notebook.Cell, c *store.Connection) {
		found = found || c.Options["allow_endpoints"] == "true"
	})

	return found
}

// productionWrites names the production connections a document writes to, for
// a question.
func (s *Server) productionWrites(ctx context.Context, user *store.User, doc notebook.Document) string {
	msg := ""

	s.writeTargets(ctx, user, doc, func(cell notebook.Cell, c *store.Connection) {
		if c.Production {
			msg += "\n\nPRODUCTION: cell " + cell.Path + " writes to " + c.Name
		}
	})

	return msg
}

// shownWrites lists the cells of a document that write or send, for a
// question; empty when none does.
func shownWrites(doc notebook.Document) string {
	var b strings.Builder

	for _, c := range doc.Cells {
		if !c.Write || !c.Enabled {
			continue
		}

		what := c.SQL

		switch {
		case c.Sink != nil:
			what = strings.TrimSpace(c.Sink.Method + " " + c.Sink.Path + "\n" + c.SQL)
		case c.Transfer != nil:
			what = "into " + c.Transfer.Schema + "." + c.Transfer.Table + "\n" + c.SQL
		case c.Program != nil:
			what = c.Program.Code
		}

		b.WriteString("\n\ncell " + c.Path + " writes:\n" + what)
	}

	return cut(b.String(), 6000)
}
