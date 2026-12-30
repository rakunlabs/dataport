package datastore

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// An http connection is a REST API notebooks send rows to and read rows
// from. The admin fixes its base URL, its account and, in the "allow"
// option, the methods and paths that may be called, one rule per line:
//
//	POST /v1/hierarchies/*/bulk-import
//	GET,DELETE /v1/items/**
//
// * stands for one path segment, ** at the end for any that follow.

func init() {
	engine.RegisterExternal(engine.External{
		Type: "http", Kind: engine.KindHTTP,
		Check: func(c *store.Connection) error {
			if c.UserCredentials {
				return errors.New("an HTTP API is used with a shared account")
			}

			if err := checkSSL(c); err != nil {
				return err
			}

			if _, err := apiBase(c); err != nil {
				return err
			}

			if h := c.Options["auth_header"]; h != "" && !validHeaderName(h) {
				return errors.New("the authentication header name is not valid")
			}

			_, err := parseAllow(c.Options["allow"])

			return err
		},
		Test: func(ctx context.Context, c *store.Connection, password string) error {
			a, err := OpenAPI(c, password)
			if err != nil {
				return err
			}
			defer a.Close()

			res, err := a.send(ctx, http.MethodGet, "/", nil, nil, "", 1<<10)
			if err != nil {
				return err
			}

			// Any other answer, also a 404, shows the API is reached.
			if res.Status == http.StatusUnauthorized {
				return &engine.ConnError{Err: errors.New("the API refused the account (401)"), Auth: true}
			}

			return nil
		},
	})
}

type apiRule struct {
	methods  []string
	segments []string
	rest     bool
}

var apiMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

func parseAllow(raw string) ([]apiRule, error) {
	var rules []apiRule

	for line := range strings.Lines(raw) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}

		methods, path, ok := strings.Cut(line, " ")
		path = strings.TrimSpace(path)

		if !ok || !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "?# ") {
			return nil, fmt.Errorf("allowed request %q must be a method and a path, such as POST /v1/items/*", line)
		}

		r := apiRule{methods: strings.Split(strings.ToUpper(methods), ",")}

		for _, m := range r.methods {
			if !slices.Contains(apiMethods, m) {
				return nil, fmt.Errorf("allowed request %q has an unknown method", line)
			}
		}

		r.segments = strings.Split(path[1:], "/")
		if last := len(r.segments) - 1; r.segments[last] == "**" {
			r.segments, r.rest = r.segments[:last], true
		}

		if slices.ContainsFunc(r.segments, func(s string) bool { return s != "*" && strings.Contains(s, "*") }) {
			return nil, fmt.Errorf("allowed request %q: * stands for a whole path segment, and ** goes last", line)
		}

		rules = append(rules, r)
	}

	if len(rules) == 0 {
		return nil, errors.New("list the requests notebooks may make, such as POST /v1/items/*")
	}

	return rules, nil
}

func (r apiRule) matches(method string, segments []string) bool {
	if !slices.Contains(r.methods, method) || len(segments) < len(r.segments) || !r.rest && len(segments) != len(r.segments) {
		return false
	}

	for i, s := range r.segments {
		if s != "*" && s != segments[i] {
			return false
		}
	}

	return true
}

// apiBase reads the base URL, which may hold a path.
func apiBase(c *store.Connection) (*url.URL, error) {
	raw := strings.TrimSpace(c.Host)
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}

	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the address must be a base URL such as https://api.example.com/v2, without an account or a query")
	}

	if ssl := c.Options["ssl"]; ssl == "true" || ssl == "skip-verify" {
		u.Scheme = "https"
	}

	if c.Port != 0 {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(c.Port))
	}

	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""

	return u, nil
}

// API calls one HTTP API within the requests its connection allows.
type API struct {
	base   *url.URL
	client *http.Client
	allow  []apiRule
	// authName and authValue are the header that signs a request in.
	authName, authValue string
}

// OpenAPI returns a client for an http connection, whose proxy is decrypted.
func OpenAPI(c *store.Connection, password string) (*API, error) {
	if c.DBType != "http" {
		return nil, fmt.Errorf("%s is not an HTTP API", c.DBType)
	}

	base, err := apiBase(c)
	if err != nil {
		return nil, err
	}

	allow, err := parseAllow(c.Options["allow"])
	if err != nil {
		return nil, err
	}

	client, err := engine.HTTPClient(c)
	if err != nil {
		return nil, err
	}

	// A redirect could lead past the allowed paths or to another host.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	if t, ok := client.Transport.(*http.Transport); ok && c.Options["ssl"] == "skip-verify" {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // admin opt-in
	}

	a := &API{base: base, client: client, allow: allow, authName: "Authorization"}

	switch header := c.Options["auth_header"]; {
	case header != "":
		a.authName, a.authValue = http.CanonicalHeaderKey(header), password
	case c.Username != "":
		a.authValue = basicAuth(c.Username, password)
	case password != "":
		a.authValue = "Bearer " + password
	}

	return a, nil
}

func (a *API) Close() { a.client.CloseIdleConnections() }

func validHeaderName(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	})
}

// Headers a cell may not set: the account's, and those the client writes.
var apiHeaders = []string{
	"Authorization", "Proxy-Authorization", "Cookie", "Host", "Content-Length", "Content-Type",
	"Transfer-Encoding", "Connection", "Upgrade", "Te", "Trailer", "Accept-Encoding",
}

// Check refuses a request the connection does not allow. The path is
// relative to the base URL, escaped, and may carry a query.
func (a *API) Check(method, path string, headers map[string]string) error {
	raw, query, _ := strings.Cut(path, "?")
	if !strings.HasPrefix(raw, "/") || strings.ContainsAny(path, "#\\") ||
		strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return refused("path %q must start with / and be URL-escaped", path)
	}

	if _, err := url.ParseQuery(query); err != nil {
		return refused("the query of %q is not valid", path)
	}

	segments := strings.Split(raw[1:], "/")
	for i, s := range segments {
		v, err := url.PathUnescape(s)
		if err != nil {
			return refused("path %q is not valid", path)
		}

		// An API may read these as other paths than the one checked here.
		if v == "." || v == ".." || strings.ContainsAny(v, "/\\%;") || v == "" && len(segments) > 1 {
			return refused("path %q has an empty part or one with characters that could change the path", path)
		}

		segments[i] = v
	}

	if !slices.ContainsFunc(a.allow, func(r apiRule) bool { return r.matches(method, segments) }) {
		return refused("%s %s is not among the requests this connection allows", method, raw)
	}

	for name := range headers {
		name = http.CanonicalHeaderKey(name)
		if slices.Contains(apiHeaders, name) || name == a.authName {
			return refused("header %s is set by the connection", name)
		}
	}

	return nil
}

// Follow turns the address of a next page, given in the answer to the
// request at path, into a path below the base URL. Another host or a path
// outside the base is refused; requests always go to the base URL.
func (a *API) Follow(path, next string) (string, error) {
	current, err := url.Parse(a.base.String() + path)
	if err != nil {
		return "", err
	}

	u, err := current.Parse(next)
	if err != nil {
		return "", refused("the address of the next page is not valid")
	}

	rest, ok := strings.CutPrefix(u.EscapedPath(), a.base.EscapedPath())
	if !strings.EqualFold(u.Hostname(), a.base.Hostname()) || !ok || !strings.HasPrefix(rest, "/") {
		return "", refused("the next page %q is outside this connection's address", next)
	}

	if u.RawQuery != "" {
		rest += "?" + u.RawQuery
	}

	return rest, nil
}

var nextLink = regexp.MustCompile(`<([^>]*)>([^<]*)`)

// NextLink is the rel="next" address of the Link headers, or "".
func (r *APIResponse) NextLink() string {
	for _, m := range nextLink.FindAllStringSubmatch(strings.Join(r.Link, ", "), -1) {
		for _, param := range strings.FieldsFunc(m[2], func(c rune) bool { return c == ';' || c == ',' }) {
			name, value, _ := strings.Cut(strings.TrimSpace(param), "=")
			if strings.EqualFold(strings.TrimSpace(name), "rel") && slices.Contains(strings.Fields(strings.ToLower(strings.Trim(strings.TrimSpace(value), `"`))), "next") {
				return m[1]
			}
		}
	}

	return ""
}

// APIResponse is an answer; Body is cut at the limit asked for.
type APIResponse struct {
	Status int
	// Link holds the Link headers.
	Link      []string
	Body      []byte
	Truncated bool
}

func (r *APIResponse) OK() bool { return r.Status >= 200 && r.Status < 300 }

// Do makes an allowed request with a body of a type, or none when body is
// nil.
func (a *API) Do(ctx context.Context, method, path string, headers map[string]string, body []byte, contentType string, limit int64) (*APIResponse, error) {
	if err := a.Check(method, path, headers); err != nil {
		return nil, err
	}

	return a.send(ctx, method, path, headers, body, contentType, limit)
}

func (a *API) send(ctx context.Context, method, path string, headers map[string]string, body []byte, contentType string, limit int64) (*APIResponse, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, a.base.String()+path, r)
	if err != nil {
		return nil, err
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}

	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}

	if a.authValue != "" {
		req.Header.Set(a.authName, a.authValue)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		return nil, &engine.ConnError{Err: fmt.Errorf("http; %w", err)}
	}
	defer func() { _ = resp.Body.Close() }()

	out := &APIResponse{Status: resp.StatusCode, Link: resp.Header.Values("Link")}

	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(data)) > limit {
		data, out.Truncated = data[:limit], true
	}

	out.Body = data

	// The API has answered: its status counts, even when the body broke off.
	if err != nil {
		out.Truncated = true
	}

	return out, nil
}
