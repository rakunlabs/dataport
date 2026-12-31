package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rakunlabs/dataport/internal/store"
)

// Failed scheduled runs are reported to a webhook and by email, over SMTP
// or the Nightmail HTTP API (https://nightmail.dev/docs). A report names
// the schedule, the notebook and the state of each cell. It never holds
// SQL, rows or database errors, and parameter values only where the
// schedule's own email template prints them. A schedule may also ask for an
// email about completed runs.

const (
	notificationSetting = "notifications"
	notifyTimeout       = 40 * time.Second
	notifyAttempts      = 3
	maxNotifyEmails     = 20

	mailSMTP      = "smtp"
	mailNightmail = "nightmail"
	nightmailURL  = "https://nightmail.dev"
	// Larger files go to Nightmail as raw bytes, not as base64 in JSON.
	nightmailJSONFile = 8 << 20
)

type notificationConfig struct {
	// The webhook's URL often carries its own secret, so it is sealed.
	WebhookEnabled bool   `json:"webhook_enabled"`
	WebhookURLEnc  string `json:"webhook_url_enc,omitempty"`
	// Mail is smtp, nightmail or empty for no email.
	Mail string   `json:"mail"`
	From string   `json:"from"`
	To   []string `json:"to"`
	// Attach adds the state of every cell as a text file.
	Attach bool `json:"attach"`
	// ProgramTo lists who notebook programs may email: addresses, or
	// @example.com for a whole domain. Empty allows nobody.
	ProgramTo []string `json:"program_to"`

	SMTPHost string `json:"smtp_host"`
	SMTPPort int    `json:"smtp_port"`
	// SMTPTLS is starttls, tls or none.
	SMTPTLS         string `json:"smtp_tls"`
	SMTPUsername    string `json:"smtp_username"`
	SMTPPasswordEnc string `json:"smtp_password_enc,omitempty"`

	NightmailURL    string `json:"nightmail_url"`
	NightmailKeyEnc string `json:"nightmail_key_enc,omitempty"`
}

func (s *Server) notificationConfig(ctx context.Context) (notificationConfig, error) {
	cfg := notificationConfig{To: []string{}, ProgramTo: []string{}, SMTPPort: 587, SMTPTLS: "starttls", NightmailURL: nightmailURL}
	raw, err := s.store.GetSetting(ctx, notificationSetting)
	if errors.Is(err, store.ErrNotFound) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return cfg, fmt.Errorf("decode notification settings; %w", err)
	}
	return cfg, nil
}

// checkEmails trims a list of plain addresses and refuses invalid ones.
func checkEmails(in []string) ([]string, error) {
	out := []string{}
	for _, raw := range in {
		if raw = strings.TrimSpace(raw); raw == "" {
			continue
		}
		a, err := mail.ParseAddress(raw)
		if err != nil || a.Address != raw || len(raw) > 254 {
			return nil, fmt.Errorf("%q is not an email address", raw)
		}
		if !slices.Contains(out, raw) {
			out = append(out, raw)
		}
	}
	if len(out) > maxNotifyEmails {
		return nil, fmt.Errorf("at most %d email addresses", maxNotifyEmails)
	}
	return out, nil
}

func checkNotifyURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil {
		return errors.New("the address must be an http(s) URL")
	}
	return nil
}

func (c *notificationConfig) check() error {
	var err error
	if c.To, err = checkEmails(c.To); err != nil {
		return err
	}
	allowed := []string{}
	for _, a := range c.ProgramTo {
		if a = strings.ToLower(strings.TrimSpace(a)); a == "" {
			continue
		}
		// A domain is checked as an address in it.
		full := a
		if strings.HasPrefix(a, "@") {
			full = "x" + a
		}
		if _, err := checkEmails([]string{full}); err != nil {
			return fmt.Errorf("%q is neither an email address nor a domain such as @example.com", a)
		}
		allowed = append(allowed, a)
	}
	if len(allowed) > 100 {
		return errors.New("at most 100 recipients for programs")
	}
	c.ProgramTo = allowed
	if c.WebhookEnabled && c.WebhookURLEnc == "" {
		return errors.New("enter the webhook URL")
	}
	if c.Mail == "" {
		return nil
	}
	if _, err := mail.ParseAddress(c.From); err != nil {
		return errors.New("the sender must be an email address, optionally as Name <address>")
	}
	switch c.Mail {
	case mailSMTP:
		if c.SMTPHost == "" || strings.ContainsAny(c.SMTPHost, "/: \r\n") || c.SMTPPort < 1 || c.SMTPPort > 65535 {
			return errors.New("enter the SMTP host and port")
		}
		if !slices.Contains([]string{"starttls", "tls", "none"}, c.SMTPTLS) {
			return errors.New("unknown SMTP encryption")
		}
		if c.SMTPTLS == "none" && c.SMTPUsername != "" {
			return errors.New("an SMTP account needs an encrypted connection")
		}
	case mailNightmail:
		if err := checkNotifyURL(c.NightmailURL); err != nil {
			return err
		}
		if c.NightmailKeyEnc == "" {
			return errors.New("enter the Nightmail API key")
		}
	default:
		return errors.New("unknown email service")
	}
	return nil
}

// ////////////////////////////////////////////
// the report

type failureNotice struct {
	Event string `json:"event"`
	// Text is the message in one line, which Slack and similar show.
	Text     string `json:"text"`
	Instance string `json:"instance,omitempty"`
	URL      string `json:"url,omitempty"`
	Time     string `json:"time"`
	Schedule struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"schedule"`
	Notebook struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Path string `json:"path"`
	} `json:"notebook"`
	RunAs string         `json:"run_as"`
	Run   notebookResult `json:"run"`

	emails []string
	mail   store.ScheduleMail
	cron   string
	inputs map[string]any
	// attempts counts the runs that failed before the report.
	attempts int
}

func (f *failureNotice) completed() bool { return f.Run.Status == "completed" }

func scheduleNotice(v *store.NotebookSchedule, run notebookResult) failureNotice {
	f := failureNotice{Event: "notebook.schedule.failed", Time: time.Now().UTC().Format(time.RFC3339), RunAs: v.Username, Run: run, emails: v.NotifyEmails, mail: v.NotifyMail, cron: v.CronSpec, inputs: v.Inputs}
	if v.RunAsName != "" {
		f.RunAs = v.RunAsName
	}
	f.Schedule.ID, f.Schedule.Name = v.ID, v.Name
	f.Notebook.ID, f.Notebook.Name, f.Notebook.Path = v.NotebookID, v.NotebookName, v.NotebookPath
	if f.completed() {
		f.Event = "notebook.schedule.completed"
		f.Text = fmt.Sprintf("Scheduled notebook %q (%s) completed", v.NotebookName, v.Name)
		return f
	}
	f.attempts = v.Attempt + 1
	f.Text = fmt.Sprintf("Scheduled notebook %q (%s) did not complete: %s", v.NotebookName, v.Name, strings.ReplaceAll(run.Status, "_", " "))
	for _, c := range run.Cells {
		if c.Status != "completed" {
			f.Text += " at cell " + c.Path
			break
		}
	}
	return f
}

func (f *failureNotice) body() string {
	b := f.Text + "\n\n"
	if f.Run.Error != "" {
		b += "Reason: " + f.Run.Error + "\n"
	}
	b += "Schedule: " + f.Schedule.Name + "\nNotebook: " + f.Notebook.Name + " (" + f.Notebook.Path + ")\nRuns as: " + f.RunAs + "\nTime: " + f.Time + "\n"
	if f.attempts > 1 {
		b += "Attempts: " + strconv.Itoa(f.attempts) + "\n"
	}
	if f.Run.ID != "" {
		b += "Run: " + f.Run.ID + "\n"
	}
	if f.URL != "" {
		b += "\n" + f.URL + "\n"
	}
	return b
}

// report is the attached file: each cell with its state and requests.
func (f *failureNotice) report() []byte {
	var b bytes.Buffer
	b.WriteString(f.body() + "\n")
	w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "CELL\tCONNECTION\tSTATUS\tROWS\tDURATION MS\tREQUESTS\tFAILED")
	for _, c := range f.Run.Cells {
		requests, failed := "-", "-"
		if c.HTTP != nil {
			requests, failed = strconv.Itoa(c.HTTP.Requests), strconv.Itoa(c.HTTP.Failed)
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%s\t%s\n", c.Path, c.Connection, c.Status, c.Rows, c.DurationMS, requests, failed)
	}
	_ = w.Flush()
	return b.Bytes()
}

// ////////////////////////////////////////////
// sending

// notifyFailure sends the report every configured way; one that fails does
// not keep the others from being tried.
func (s *Server) notifyFailure(ctx context.Context, f failureNotice) error {
	cfg, err := s.notificationConfig(ctx)
	if err != nil {
		return err
	}
	f.URL = s.externalURL()
	f.Instance = instanceName(f.URL)

	var errs []error
	if cfg.WebhookEnabled && !f.completed() {
		if err := s.sendWebhook(ctx, cfg, f); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		}
	}
	// Completed runs are told only to those the schedule names.
	var to []string
	if !f.completed() {
		to = slices.Clone(cfg.To)
	}
	for _, a := range f.emails {
		if !slices.Contains(to, a) {
			to = append(to, a)
		}
	}
	if cfg.Mail != "" && len(to) > 0 {
		if err := s.sendFailureMail(ctx, cfg, to, f); err != nil {
			errs = append(errs, fmt.Errorf("email: %w", err))
		}
	}
	return errors.Join(errs...)
}

// notifyClient follows no redirects, which could take a key elsewhere.
var notifyClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// sendTime is how long sending n bytes may take on a slow line.
func sendTime(n int) time.Duration {
	return time.Duration(n/(256<<10)) * time.Second
}

// postJSON posts v, trying again when the service is busy or unreachable.
func postJSON(ctx context.Context, address string, headers map[string]string, v, out any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return postBody(ctx, address, headers, body, out)
}

func postBody(ctx context.Context, address string, headers map[string]string, body []byte, out any) error {
	for attempt := 1; ; attempt++ {
		retry, err := postOnce(ctx, address, headers, body, out)
		if err == nil || !retry || attempt == notifyAttempts {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
}

// answeredError is a refusal the service answered with.
type answeredError struct {
	status int
	msg    string
}

func (e *answeredError) Error() string { return fmt.Sprintf("answered %d: %s", e.status, e.msg) }

func postOnce(ctx context.Context, address string, headers map[string]string, body []byte, out any) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second+sendTime(len(body)))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("the address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := notifyClient.Do(req)
	if err != nil {
		// The error of the client names the URL, which may hold a secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return true, err
	}
	defer func() { _ = res.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		msg := strings.ToValidUTF8(string(data[:min(len(data), 500)]), "")
		return res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500, &answeredError{status: res.StatusCode, msg: msg}
	}
	if out != nil {
		return false, json.Unmarshal(data, out)
	}
	return false, nil
}

func (s *Server) sendWebhook(ctx context.Context, cfg notificationConfig, f failureNotice) error {
	address, err := s.cipher.Decrypt(cfg.WebhookURLEnc)
	if err != nil {
		return errSecret
	}
	return postJSON(ctx, address, nil, f, nil)
}

// mailMessage is an email as either service sends it.
type mailMessage struct {
	to            []string
	subject, text string
	// html is the same message as HTML, or empty.
	html  string
	files []mailFile
	// strict fails when a file cannot be attached, rather than send the
	// message without it.
	strict bool
}

type mailFile struct {
	name, contentType string
	content           []byte
}

// mailSubject keeps a subject on one line.
func mailSubject(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "…"
	}
	return s
}

func (s *Server) sendFailureMail(ctx context.Context, cfg notificationConfig, to []string, f failureNotice) error {
	subject, text, html := f.message(ctx)
	m := mailMessage{to: to, subject: subject, text: text, html: html}
	if cfg.Attach {
		m.files = []mailFile{{name: "run-" + cmpOr(f.Run.ID, f.Schedule.ID) + ".txt", contentType: "text/plain", content: f.report()}}
	}
	return s.sendMail(ctx, cfg, m)
}

func (s *Server) sendMail(ctx context.Context, cfg notificationConfig, m mailMessage) error {
	if cfg.Mail == mailNightmail {
		return s.sendNightmail(ctx, cfg, m)
	}
	return s.sendSMTP(ctx, cfg, m)
}

func (s *Server) sendNightmail(ctx context.Context, cfg notificationConfig, m mailMessage) error {
	key, err := s.cipher.Decrypt(cfg.NightmailKeyEnc)
	if err != nil {
		return errSecret
	}
	base := strings.TrimRight(cfg.NightmailURL, "/")
	// The key makes a repeated request send once.
	id := store.NewID()
	headers := func(step string) map[string]string {
		return map[string]string{"Authorization": "Bearer " + key, "Idempotency-Key": "dataport-" + id + "-" + step}
	}
	body := map[string]any{"from": cfg.From, "to": m.to, "kind": "transactional", "subject": m.subject, "autoSubmitted": "auto-generated"}
	note := func(missing string) {
		if m.text != "" {
			body["text"] = m.text + missing
		}
		if m.html != "" {
			body["html"] = m.html
			if missing != "" {
				body["html"] = m.html + "<p>" + strings.TrimSpace(missing) + "</p>"
			}
		}
	}
	note("")
	var files []string
	for i, f := range m.files {
		var file struct {
			ID string `json:"id"`
		}
		h := headers("file" + strconv.Itoa(i))
		if len(f.content) > nightmailJSONFile {
			h["Content-Type"], h["X-Nightmail-Filename"], h["X-Nightmail-Disposition"] = f.contentType, url.PathEscape(f.name), "attachment"
			err = postBody(ctx, base+"/v1/attachments/upload", h, f.content, &file)
		} else {
			err = postJSON(ctx, base+"/v1/attachments", h, map[string]any{
				"filename": f.name, "contentType": f.contentType, "disposition": "attachment", "content": base64.StdEncoding.EncodeToString(f.content),
			}, &file)
		}
		if err == nil && file.ID == "" {
			err = errors.New("the service gave no attachment")
		}
		if err != nil {
			if m.strict {
				return fmt.Errorf("attachment %s: %w", f.name, err)
			}
			continue
		}
		files = append(files, file.ID)
	}
	const missing = "\nThe report could not be attached.\n"
	if len(files) > 0 {
		body["attachments"] = files
	}
	if len(files) < len(m.files) {
		note(missing)
	}
	err = postJSON(ctx, base+"/v1/emails/send", headers("mail"), body, nil)
	// Some senders may not attach files, such as Nightmail's built-in
	// domain; a refused email was not queued, so it goes again without.
	var refused *answeredError
	if !m.strict && len(files) > 0 && errors.As(err, &refused) && refused.status == http.StatusUnprocessableEntity {
		delete(body, "attachments")
		note(missing)
		return postJSON(ctx, base+"/v1/emails/send", headers("plain"), body, nil)
	}
	return err
}

func (s *Server) sendSMTP(ctx context.Context, cfg notificationConfig, m mailMessage) error {
	password, err := s.cipher.Decrypt(cfg.SMTPPasswordEnc)
	if err != nil {
		return errSecret
	}
	from, err := mail.ParseAddress(cfg.From)
	if err != nil {
		return err
	}
	msg, err := mimeMessage(from, m)
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort)))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	deadline := time.Now().Add(20*time.Second + sendTime(len(msg)))
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	tlsConfig := &tls.Config{ServerName: cfg.SMTPHost, MinVersion: tls.VersionTLS12}
	if cfg.SMTPTLS == "tls" {
		conn = tls.Client(conn, tlsConfig)
	}
	c, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if cfg.SMTPTLS == "starttls" {
		if err := c.StartTLS(tlsConfig); err != nil {
			return err
		}
	}
	if cfg.SMTPUsername != "" {
		if err := c.Auth(smtp.PlainAuth("", cfg.SMTPUsername, password, cfg.SMTPHost)); err != nil {
			return err
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return err
	}
	for _, a := range m.to {
		if err := c.Rcpt(a); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	// The server has taken the message; a failed goodbye changes nothing.
	_ = c.Quit()
	return nil
}

func mimeMessage(from *mail.Address, m mailMessage) ([]byte, error) {
	var b bytes.Buffer
	parts := multipart.NewWriter(&b)
	_, domain, _ := strings.Cut(from.Address, "@")
	fmt.Fprintf(&b, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@%s>\r\nMIME-Version: 1.0\r\nAuto-Submitted: auto-generated\r\nContent-Type: multipart/mixed; boundary=%s\r\n\r\n",
		from.String(), strings.Join(m.to, ", "), mime.QEncoding.Encode("utf-8", m.subject), time.Now().Format(time.RFC1123Z), store.NewID(), domain, parts.Boundary())
	// A reader shows the last alternative it can, so HTML goes last.
	var body bytes.Buffer
	alternatives := multipart.NewWriter(&body)
	for _, v := range []struct{ kind, text string }{{"text/plain", m.text}, {"text/html", m.html}} {
		if v.text == "" {
			continue
		}
		p, err := alternatives.CreatePart(textproto.MIMEHeader{"Content-Type": {v.kind + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}})
		if err != nil {
			return nil, err
		}
		q := quotedprintable.NewWriter(p)
		if _, err := io.WriteString(q, v.text); err != nil {
			return nil, err
		}
		if err := q.Close(); err != nil {
			return nil, err
		}
	}
	if err := alternatives.Close(); err != nil {
		return nil, err
	}
	p, err := parts.CreatePart(textproto.MIMEHeader{"Content-Type": {"multipart/alternative; boundary=" + alternatives.Boundary()}})
	if err != nil {
		return nil, err
	}
	if _, err := p.Write(body.Bytes()); err != nil {
		return nil, err
	}
	for _, f := range m.files {
		p, err := parts.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {f.contentType + "; charset=utf-8"},
			"Content-Transfer-Encoding": {"base64"},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": f.name})},
		})
		if err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(f.content)
		for line := range slices.Chunk([]byte(enc), 76) {
			if _, err := p.Write(append(slices.Clone(line), '\r', '\n')); err != nil {
				return nil, err
			}
		}
	}
	if err := parts.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ////////////////////////////////////////////
// settings

// notificationView shows the settings without their secrets.
type notificationView struct {
	notificationConfig
	// WebhookHost tells which webhook is saved.
	WebhookHost     string `json:"webhook_host"`
	HasSMTPPassword bool   `json:"has_smtp_password"`
	HasNightmailKey bool   `json:"has_nightmail_key"`
}

func (s *Server) adminGetNotifications(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.notificationConfig(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	v := notificationView{notificationConfig: cfg, HasSMTPPassword: cfg.SMTPPasswordEnc != "", HasNightmailKey: cfg.NightmailKeyEnc != ""}
	if cfg.WebhookURLEnc != "" {
		if raw, err := s.cipher.Decrypt(cfg.WebhookURLEnc); err == nil {
			if u, err := url.Parse(raw); err == nil {
				v.WebhookHost = u.Host
			}
		}
	}
	v.WebhookURLEnc, v.SMTPPasswordEnc, v.NightmailKeyEnc = "", "", ""
	writeJSON(w, http.StatusOK, v)
}

func (s *Server) adminSetNotifications(w http.ResponseWriter, r *http.Request) {
	var in struct {
		notificationConfig
		// A nil secret keeps the saved one; "" removes it.
		WebhookURL   *string `json:"webhook_url"`
		SMTPPassword *string `json:"smtp_password"`
		NightmailKey *string `json:"nightmail_key"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	old, err := s.notificationConfig(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	cfg := in.notificationConfig
	cfg.From, cfg.SMTPHost, cfg.SMTPUsername = strings.TrimSpace(cfg.From), strings.TrimSpace(cfg.SMTPHost), strings.TrimSpace(cfg.SMTPUsername)
	if cfg.NightmailURL = strings.TrimRight(strings.TrimSpace(cfg.NightmailURL), "/"); cfg.NightmailURL == "" {
		cfg.NightmailURL = nightmailURL
	}
	// Saved secrets only go to the server they were saved for.
	cfg.WebhookURLEnc, cfg.SMTPPasswordEnc, cfg.NightmailKeyEnc = old.WebhookURLEnc, "", ""
	if cfg.SMTPHost == old.SMTPHost && cfg.SMTPPort == old.SMTPPort && cfg.SMTPUsername == old.SMTPUsername {
		cfg.SMTPPasswordEnc = old.SMTPPasswordEnc
	}
	if cfg.NightmailURL == old.NightmailURL {
		cfg.NightmailKeyEnc = old.NightmailKeyEnc
	}
	if in.WebhookURL != nil && strings.TrimSpace(*in.WebhookURL) != "" {
		if err := checkNotifyURL(strings.TrimSpace(*in.WebhookURL)); err != nil {
			writeError(w, http.StatusBadRequest, "webhook: "+err.Error())
			return
		}
	}
	for _, secret := range []struct {
		value *string
		enc   *string
	}{{in.WebhookURL, &cfg.WebhookURLEnc}, {in.SMTPPassword, &cfg.SMTPPasswordEnc}, {in.NightmailKey, &cfg.NightmailKeyEnc}} {
		if secret.value == nil {
			continue
		}
		*secret.enc = ""
		if v := strings.TrimSpace(*secret.value); v != "" {
			if *secret.enc, err = s.cipher.Encrypt(v); err != nil {
				writeStoreError(w, err)
				return
			}
		}
	}
	if err := cfg.check(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := s.store.SetSetting(r.Context(), notificationSetting, string(data)); err != nil {
		writeStoreError(w, err)
		return
	}
	s.adminGetNotifications(w, r)
}

// adminTestNotifications sends a sample report with the saved settings.
func (s *Server) adminTestNotifications(w http.ResponseWriter, r *http.Request) {
	f := scheduleNotice(&store.NotebookSchedule{ID: "test", Name: "Test", NotebookID: "test", NotebookName: "Test message", NotebookPath: "test", Username: currentUser(r).Username},
		notebookResult{ID: "test", Status: "failed", Error: "this is a test, nothing failed", Cells: []notebookCellResult{{Path: "example", Status: "failed"}}})
	ctx, cancel := context.WithTimeout(r.Context(), notifyTimeout)
	defer cancel()
	if err := s.notifyFailure(ctx, f); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
