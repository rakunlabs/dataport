// Package engine runs SQL against the target databases the admin defined.
//
// Every request runs on one pooled connection inside one transaction. A
// read-only grant gets a read-only transaction and only statements that read;
// the database privileges of the configured account remain the real limit.
package engine

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/rakunlabs/dataport/internal/store"
)

type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type ResultSet struct {
	Statement    string   `json:"statement"`
	Kind         string   `json:"kind"` // "rows" or "exec"
	Columns      []Column `json:"columns,omitempty"`
	Rows         [][]any  `json:"rows,omitempty"`
	RowsAffected int64    `json:"rows_affected"`
	Truncated    bool     `json:"truncated"`
	DurationMS   int64    `json:"duration_ms"`
	Error        string   `json:"error,omitempty"`
}

type Object struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // "table", "view", "materialized_view", "foreign_table"
}

type ColumnInfo struct {
	Name       string `json:"name"`
	Type       string `json:"type"`
	Nullable   bool   `json:"nullable"`
	Default    string `json:"default"`
	PrimaryKey bool   `json:"primary_key"`
	// Extra holds what the type and default leave out but the column keeps,
	// such as MySQL's AUTO_INCREMENT.
	Extra string `json:"extra,omitempty"`
	// Auto is "identity" for a column the database numbers and "generated"
	// for a computed one, as far as the database tells; a new row leaves
	// both out.
	Auto string `json:"auto,omitempty"`
}

type ExecRequest struct {
	// Args belong to exactly one SQL statement; notebook templates bind values.
	Args     []any
	QueryID  string
	UserID   string
	SQL      string
	ReadOnly bool
	MaxRows  int
	// Skip leaves out the first rows of each result before MaxRows count,
	// for paging through a result by running it again.
	Skip    int
	Timeout time.Duration
	// TxID keeps a transaction open over several runs, until EndTx; empty
	// runs in a transaction of its own. TxContinue says the client expects
	// it open already, so a lost one is reported instead of replaced.
	TxID       string
	TxContinue bool
	// Source names where the run came from (web, mcp, notebook), for the
	// list of running requests.
	Source string
}

type ExecResult struct {
	Results    []*ResultSet `json:"results"`
	DurationMS int64        `json:"duration_ms"`
	// Committed is false when the transaction was rolled back, because the
	// grant is read-only or a statement failed.
	Committed bool `json:"committed"`
	// Transactional is false for databases without transactions, where each
	// statement takes effect on its own and nothing can be rolled back.
	Transactional bool `json:"transactional"`
	// TxOpen is set when the run went into a manual transaction that stays
	// open, with its statements so far and its start in Unix milliseconds.
	TxOpen       bool  `json:"tx_open,omitempty"`
	TxStatements int   `json:"tx_statements,omitempty"`
	TxStartedAt  int64 `json:"tx_started_at,omitempty"`
	// TxRolledBack is set when a stopped run rolled the manual transaction
	// back.
	TxRolledBack bool `json:"tx_rolled_back,omitempty"`
}

// TotalRows is the number of rows read plus rows affected, for the log.
func (r *ExecResult) TotalRows() int64 {
	var n int64
	for _, rs := range r.Results {
		n += int64(len(rs.Rows)) + rs.RowsAffected
	}

	return n
}

func (r *ExecResult) FirstError() string {
	for _, rs := range r.Results {
		if rs.Error != "" {
			return rs.Error
		}
	}

	return ""
}

type Manager struct {
	mu       sync.Mutex
	pools    map[string]*pool
	defaults store.Limits
	idle     time.Duration
	onClose  func(keys []string)

	runMu sync.Mutex
	// running holds the cancel functions of tracked requests by user and
	// query id; a reused id cancels every request that carries it.
	running map[runKey][]*running

	// txMu guards the manual transactions, by user and tab.
	txMu sync.Mutex
	txs  map[txKey]*openTx

	// unseal reads the encrypted proxy of a connection; nil leaves a
	// connection with a proxy unopened.
	unseal func(string) (string, error)
}

// SetUnseal gives the engine the function that decrypts stored secrets, for
// the proxy a connection is opened through.
func (m *Manager) SetUnseal(fn func(string) (string, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.unseal = fn
}

// withProxy is c with its proxy decrypted into ProxyURL, for the drivers.
// A connection from a form being tested carries ProxyURL already.
func (m *Manager) withProxy(c *store.Connection) (*store.Connection, error) {
	if c.ProxyEnc == "" || c.ProxyURL != "" {
		return c, nil
	}

	if m.unseal == nil {
		return nil, errors.New("the connection's proxy cannot be read")
	}

	raw, err := m.unseal(c.ProxyEnc)
	if err != nil {
		return nil, errors.New("the connection's proxy cannot be read; enter it again in the connection settings")
	}

	out := *c
	out.ProxyURL = raw

	return &out, nil
}

type runKey struct{ userID, queryID string }

// DefaultLimits are the pool settings a connection gets when neither the
// admin nor the user set them.
var DefaultLimits = store.Limits{MaxOpen: 5, MaxIdle: 5, MaxLifetimeSec: 3600, MaxIdleTimeSec: 300}

// NewManager keeps one pool per connection, or per user for connections where
// users sign in with their own account. defaults fill the limits a connection
// leaves at zero; idle closes pools unused for that long.
func NewManager(defaults store.Limits, idle time.Duration) *Manager {
	return &Manager{
		pools:    map[string]*pool{},
		defaults: DefaultLimits.Merge(defaults),
		idle:     idle,
		running:  map[runKey][]*running{},
		txs:      map[txKey]*openTx{},
	}
}

// Limits returns the effective pool settings of a connection.
func (m *Manager) Limits(c *store.Connection) store.Limits {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.defaults.Merge(c.Limits)
}

// SetDefaults changes the pool defaults and the idle timeout while running;
// open pools pick up new limits on their next use.
func (m *Manager) SetDefaults(defaults store.Limits, idle time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.defaults = DefaultLimits.Merge(defaults)
	m.idle = idle
}

// Test opens a fresh connection with the given settings and pings it.
func (m *Manager) Test(ctx context.Context, c *store.Connection, password string) error {
	if e, ok := externals[c.DBType]; ok && e.Test != nil {
		pc, err := m.withProxy(c)
		if err != nil {
			return err
		}

		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		return e.Test(ctx, pc, password)
	}

	d, err := DriverFor(c)
	if err != nil {
		return err
	}

	pc, err := m.withProxy(c)
	if err != nil {
		return err
	}

	db, err := d.Open(pc, password)
	if err != nil {
		return openErr(c, err)
	}
	defer func() { _ = db.Close() }()

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		return connErrFor(c, "ping; %w", err)
	}

	return nil
}

// Schemas, Objects and Columns read metadata on a pooled connection. The
// connection is taken first so that failing to reach the database is
// reported as a ConnError, apart from errors of the metadata query.

func (m *Manager) meta(ctx context.Context, c *store.Connection, password string,
	fn func(ctx context.Context, d Driver, conn *sql.Conn) error,
) error {
	p, err := m.pool(c, password)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	conn, err := p.db.Conn(ctx)
	if err != nil {
		return connErrFor(c, "connect; %w", err)
	}
	defer func() { _ = conn.Close() }()

	return fn(ctx, p.driver, conn)
}

func (m *Manager) Schemas(ctx context.Context, c *store.Connection, password string) ([]string, error) {
	var list []string

	err := m.meta(ctx, c, password, func(ctx context.Context, d Driver, conn *sql.Conn) (err error) {
		list, err = d.Schemas(ctx, conn, c)

		return err
	})

	return list, err
}

func (m *Manager) Objects(ctx context.Context, c *store.Connection, password, schema string) ([]Object, error) {
	var list []Object

	err := m.meta(ctx, c, password, func(ctx context.Context, d Driver, conn *sql.Conn) (err error) {
		list, err = d.Objects(ctx, conn, schema)

		return err
	})

	return list, err
}

// ResolveTable names the schema a table without one is read from. ok is
// false when the driver cannot tell.
func (m *Manager) ResolveTable(ctx context.Context, c *store.Connection, password, table string) (schema string, ok bool, err error) {
	err = m.meta(ctx, c, password, func(ctx context.Context, d Driver, conn *sql.Conn) error {
		r, can := d.(TableResolver)
		if !can {
			return nil
		}

		ok = true
		schema, err = r.ResolveTable(ctx, conn, table)

		return err
	})

	return schema, ok, err
}

func (m *Manager) Columns(ctx context.Context, c *store.Connection, password, schema, table string) ([]ColumnInfo, error) {
	var list []ColumnInfo

	err := m.meta(ctx, c, password, func(ctx context.Context, d Driver, conn *sql.Conn) (err error) {
		list, err = d.Columns(ctx, conn, schema, table)
		if err != nil {
			return err
		}

		markAuto(d.Type(), list, autoColumns(ctx, d, conn, schema, table))

		return nil
	})

	return list, err
}

// markAuto sets Auto from what the database told, and from the numbered
// columns it does not report: serial defaults, AUTO_INCREMENT and SQLite's
// INTEGER PRIMARY KEY.
func markAuto(dbType string, list []ColumnInfo, auto map[string]string) {
	keys := 0

	for _, c := range list {
		if c.PrimaryKey {
			keys++
		}
	}

	for i := range list {
		c := &list[i]
		c.Auto = auto[strings.ToLower(c.Name)]

		switch {
		case c.Auto != "":
		case strings.Contains(strings.ToLower(c.Default), "nextval("), strings.Contains(strings.ToLower(c.Extra), "auto_increment"):
			c.Auto = "identity"
		case dbType == "sqlite" && c.PrimaryKey && keys == 1 && strings.EqualFold(strings.TrimSpace(c.Type), "integer"):
			c.Auto = "identity"
		}
	}
}
