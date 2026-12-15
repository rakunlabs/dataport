package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/rakunlabs/dataport/internal/engine"
	"github.com/rakunlabs/dataport/internal/store"
)

// KeyValueType is a key-value database type, such as Redis.
type KeyValueType struct {
	Type        string
	DefaultPort int
	Check       func(c *store.Connection) error
	// Open returns a client for c, whose proxy is decrypted.
	Open func(c *store.Connection, password string) (KeyValueStore, error)
}

var keyValueTypes = map[string]KeyValueType{}

// RegisterKeyValue adds a key-value database type.
func RegisterKeyValue(t KeyValueType) {
	keyValueTypes[t.Type] = t

	engine.RegisterExternal(engine.External{
		Type: t.Type, Kind: engine.KindKeyValue, DefaultPort: t.DefaultPort, Check: t.Check,
		Test: func(ctx context.Context, c *store.Connection, password string) error {
			k, err := t.Open(c, password)
			if err != nil {
				return err
			}

			return k.Ping(ctx)
		},
	})
}

// OpenKeyValue returns a client for a key-value database connection, whose
// proxy is decrypted.
func OpenKeyValue(c *store.Connection, password string) (KeyValueStore, error) {
	t, ok := keyValueTypes[c.DBType]
	if !ok {
		return nil, fmt.Errorf("%s is not a key-value database", c.DBType)
	}

	return t.Open(c, password)
}

// KeyValueStore is what the key-value workspace and the agents' tools use.
// A database is numbered, as Redis numbers them.
type KeyValueStore interface {
	Ping(ctx context.Context) error
	Databases(ctx context.Context) ([]KVDatabase, error)
	Scan(ctx context.Context, db int, req ScanKeys) (*ScanKeysResult, error)
	Get(ctx context.Context, db int, key string) (*KVValue, error)
	// Set writes a whole value, replacing the key's; the key keeps its
	// expiry unless TTL is given.
	Set(ctx context.Context, db int, w KVWrite) error
	// Expire sets a key's time to live in seconds; 0 or less removes it.
	Expire(ctx context.Context, db int, key string, seconds int64) (bool, error)
	Delete(ctx context.Context, db int, keys []string) (int64, error)
	// Classify tells whether a command reads, writes, or may not run here.
	Classify(ctx context.Context, args []string) (CommandClass, error)
	Do(ctx context.Context, db int, args []string) (any, error)
}

// CommandClass is what a command does, for the access rules.
type CommandClass int

const (
	CommandRead CommandClass = iota
	CommandWrite
)

type KVDatabase struct {
	Index int   `json:"index"`
	Keys  int64 `json:"keys"`
}

type ScanKeys struct {
	// Pattern is a glob such as user:*; empty matches every key.
	Pattern string `json:"pattern,omitempty"`
	// Type keeps the keys of one type: string, hash, list, set, zset or
	// stream.
	Type string `json:"type,omitempty"`
	// Cursor is the Next of the previous page; empty starts over.
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit"`
}

type KeyInfo struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	// TTL is the time to live in milliseconds; -1 for none.
	TTL int64 `json:"ttl"`
}

type ScanKeysResult struct {
	Keys []KeyInfo `json:"keys"`
	// Next continues the scan; empty after the last page.
	Next string `json:"next"`
}

// KVValue is a key's value by its type: a string; a hash as an object;
// a list or set as an array of strings; a sorted set as members with
// scores; a stream as entries with ids and fields. Large values are cut
// at MaxElements elements, or MaxStringBytes for a string.
type KVValue struct {
	Key  string `json:"key"`
	Type string `json:"type"`
	TTL  int64  `json:"ttl"`
	// Length is the full length: bytes of a string, elements of the rest.
	Length    int64 `json:"length"`
	Value     any   `json:"value"`
	Truncated bool  `json:"truncated,omitempty"`
	// Binary is set when a string was not UTF-8: Value holds a string
	// value in base64, and the members of others as "base64:…".
	Binary bool `json:"binary,omitempty"`
}

type ZMember struct {
	Member string  `json:"member"`
	Score  float64 `json:"score"`
}

type StreamEntry struct {
	ID     string         `json:"id"`
	Fields map[string]any `json:"fields"`
}

// KVWrite is a whole value to write, in the form KVValue reads it.
type KVWrite struct {
	Key   string          `json:"key"`
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
	// TTL in seconds; nil keeps an existing key's, 0 or less removes it.
	TTL *int64 `json:"ttl,omitempty"`
	// New refuses a key that exists, so adding one replaces nothing.
	New bool `json:"new,omitempty"`
}

// Limits of a value and of a command line.
const (
	MaxElements    = 1000
	MaxStringBytes = 1 << 20
	maxKeyBytes    = 64 << 10
)

// CheckKey reports an empty or overlong key.
func CheckKey(key string) error {
	if key == "" || len(key) > maxKeyBytes {
		return fmt.Errorf("%w: key is required", ErrBadRequest)
	}

	return nil
}

// CheckScan reports what is wrong with a scan before it is sent.
func CheckScan(req *ScanKeys) error {
	req.Limit = clampLimit(req.Limit, 100)

	switch req.Type {
	case "", "string", "hash", "list", "set", "zset", "stream":
		return nil
	}

	return fmt.Errorf("%w: unknown key type %q", ErrBadRequest, req.Type)
}

// CheckWrite reports what is wrong with a value to write.
func CheckWrite(w *KVWrite) error {
	if err := CheckKey(w.Key); err != nil {
		return err
	}

	var err error

	switch w.Type {
	case "string":
		var s string
		err = json.Unmarshal(w.Value, &s)
	case "hash":
		var m map[string]string
		if err = json.Unmarshal(w.Value, &m); err == nil && len(m) == 0 {
			err = errors.New("empty")
		}
	case "list", "set":
		var l []string
		if err = json.Unmarshal(w.Value, &l); err == nil && len(l) == 0 {
			err = errors.New("empty")
		}
	case "zset":
		var z []ZMember
		if err = json.Unmarshal(w.Value, &z); err == nil && len(z) == 0 {
			err = errors.New("empty")
		}
	default:
		return fmt.Errorf("%w: only string, hash, list, set and zset values can be written; use a command for others", ErrBadRequest)
	}

	if err != nil {
		return fmt.Errorf("%w: a %s value must be %s", ErrBadRequest, w.Type, valueForm[w.Type])
	}

	return nil
}

var valueForm = map[string]string{
	"string": "a JSON string",
	"hash":   "a non-empty object of string fields",
	"list":   "a non-empty array of strings",
	"set":    "a non-empty array of strings",
	"zset":   `a non-empty array of {"member": "…", "score": 1}`,
}

// CheckKeys reports what is wrong with keys to delete.
func CheckKeys(keys []string) error {
	if len(keys) == 0 || len(keys) > MaxPoints {
		return fmt.Errorf("%w: delete 1 to %d keys at a time", ErrBadRequest, MaxPoints)
	}

	for _, k := range keys {
		if err := CheckKey(k); err != nil {
			return err
		}
	}

	return nil
}

// ParseCommand splits a command line as redis-cli does: words apart by
// spaces, "double quoted" with backslash escapes or 'single quoted'.
func ParseCommand(line string) ([]string, error) {
	var (
		args    []string
		cur     strings.Builder
		inWord  bool
		quote   rune
		escaped bool
	)

	for _, r := range line {
		switch {
		case escaped:
			switch r {
			case 'n':
				r = '\n'
			case 't':
				r = '\t'
			case 'r':
				r = '\r'
			}

			cur.WriteRune(r)

			escaped = false
		case quote == '"' && r == '\\':
			escaped = true
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '"' || r == '\'':
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()

				inWord = false
			}
		default:
			cur.WriteRune(r)

			inWord = true
		}
	}

	if quote != 0 || escaped {
		return nil, fmt.Errorf("%w: unclosed quote in the command", ErrBadRequest)
	}

	if inWord {
		args = append(args, cur.String())
	}

	if len(args) == 0 {
		return nil, fmt.Errorf("%w: command is required", ErrBadRequest)
	}

	return args, nil
}

// text is s as a JSON string when it is UTF-8.
func text(s string) (string, bool) {
	return s, utf8.ValidString(s)
}
