package datastore

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// The vector databases here talk JSON over HTTP. A host may be written as a
// URL, as cloud consoles show it: https:// turns TLS on, as the "ssl"
// option does ("", "true" or "skip-verify").

// maxResponse bounds what one answer may hold: a thousand points with
// large vectors and payloads.
const maxResponse = 64 << 20

func checkSSL(c *store.Connection) error {
	switch c.Options["ssl"] {
	case "", "false", "true", "skip-verify":
		return nil
	}

	return fmt.Errorf("unknown TLS setting %q", c.Options["ssl"])
}

// endpoint is the base URL of c and the client that reaches it.
func endpoint(c *store.Connection, defaultPort int) (string, *http.Client, error) {
	host := strings.TrimSpace(c.Host)
	scheme := "http"

	if rest, ok := strings.CutPrefix(host, "https://"); ok {
		host, scheme = rest, "https"
	} else if rest, ok := strings.CutPrefix(host, "http://"); ok {
		host = rest
	}

	host = strings.TrimRight(host, "/")
	if strings.ContainsAny(host, "/?#@") {
		return "", nil, errors.New("the host takes a host name only, without a path")
	}

	// A URL may carry its port, as Elastic Cloud shows it.
	port := c.Port
	if h, p, err := net.SplitHostPort(host); err == nil {
		host = h
		if port == 0 {
			port, _ = strconv.Atoi(p)
		}
	}

	ssl := c.Options["ssl"]
	if ssl == "true" || ssl == "skip-verify" {
		scheme = "https"
	}

	if port == 0 {
		port = defaultPort
	}

	client, err := engine.HTTPClient(c)
	if err != nil {
		return "", nil, err
	}

	if t, ok := client.Transport.(*http.Transport); ok && ssl == "skip-verify" {
		t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // admin opt-in
	}

	u := url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}

	return u.String(), client, nil
}

// storeError is an answer the database refused; its message is the
// database's, which names no host.
type storeError struct{ msg string }

func (e *storeError) Error() string { return e.msg }

func (e *storeError) Unwrap() error { return ErrBadRequest }

func refused(format string, args ...any) error {
	return &storeError{msg: fmt.Sprintf(format, args...)}
}

// errNotFound is a 404 without a JSON answer: a route the server does not
// have, for falling back to an older API.
var errNotFound = errors.New("not found")

// httpStore sends JSON requests to one database.
type httpStore struct {
	name      string
	base      string
	client    *http.Client
	header    http.Header
	userCreds bool
}

func (h *httpStore) connErr(format string, args ...any) error {
	return &engine.ConnError{Err: fmt.Errorf(h.name+"; "+format, args...), UserCredentials: h.userCreds}
}

// send makes a request and returns the status and the body, read up to
// maxResponse. Failing to reach the server is a ConnError, a refused
// account one with Auth set.
func (h *httpStore) send(ctx context.Context, method, path, contentType string, body []byte) (int, []byte, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, h.base+path, r)
	if err != nil {
		return 0, nil, err
	}

	req.Header.Set("Accept", "application/json")

	maps.Copy(req.Header, h.header)

	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := h.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return 0, nil, ctx.Err()
		}

		return 0, nil, h.connErr("%w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return 0, nil, h.connErr("%w", err)
	}

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return resp.StatusCode, data, &engine.ConnError{Err: fmt.Errorf("%s refused the account or key (%d)", h.name, resp.StatusCode), Auth: true, UserCredentials: h.userCreds}
	}

	return resp.StatusCode, data, nil
}

func (h *httpStore) sendJSON(ctx context.Context, method, path string, body any) (int, []byte, error) {
	var b []byte

	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return 0, nil, err
		}
	}

	return h.send(ctx, method, path, "application/json", b)
}

// decode reads JSON keeping numbers exact, so 64-bit ids survive.
func decode(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()

	return d.Decode(out)
}

// basicAuth is the Authorization header of an account.
func basicAuth(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func sortBy[T any](list []T, key func(T) string) {
	slices.SortFunc(list, func(a, b T) int { return strings.Compare(key(a), key(b)) })
}

// filterOf is a filter given, or nil for none.
func filterOf(f json.RawMessage) json.RawMessage {
	if len(f) == 0 || string(f) == "null" {
		return nil
	}

	return f
}

// objectFilter is a filter that must be a JSON object, as Qdrant and the
// Elasticsearch query DSL take it.
func objectFilter(f json.RawMessage) (json.RawMessage, error) {
	f = filterOf(f)
	if f == nil {
		return nil, nil
	}

	if bytes.TrimSpace(f)[0] != '{' {
		return nil, fmt.Errorf("%w: the filter must be a JSON object", ErrBadRequest)
	}

	return f, nil
}

// stringFilter is a filter that must be an expression, as Milvus takes it.
func stringFilter(f json.RawMessage) (string, error) {
	f = filterOf(f)
	if f == nil {
		return "", nil
	}

	var s string
	if err := json.Unmarshal(f, &s); err != nil {
		return "", fmt.Errorf("%w: the filter must be an expression in a string, such as lang == \"en\"", ErrBadRequest)
	}

	return strings.TrimSpace(s), nil
}
