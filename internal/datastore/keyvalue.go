package datastore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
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
	Member string `json:"member"`
	Score  Score  `json:"score"`
}

// Score is a sorted set score, written as a number, or as "inf" and "-inf"
// which JSON has no number for.
type Score float64

func (s Score) MarshalJSON() ([]byte, error) {
	switch f := float64(s); {
	case math.IsInf(f, 1):
		return []byte(`"inf"`), nil
	case math.IsInf(f, -1):
		return []byte(`"-inf"`), nil
	}

	return json.Marshal(float64(s))
}

func (s *Score) UnmarshalJSON(b []byte) error {
	var text string
	if json.Unmarshal(b, &text) == nil {
		switch strings.ToLower(text) {
		case "inf", "+inf":
			*s = Score(math.Inf(1))
		case "-inf":
			*s = Score(math.Inf(-1))
		default:
			return fmt.Errorf("a score is a number, inf or -inf")
		}

		return nil
	}

	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}

	*s = Score(f)

	return nil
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

// MaxTTL is the longest time to live, in seconds: a duration longer than
// this overflows, and Redis deletes a key given a negative one.
const MaxTTL = int64(math.MaxInt64 / int64(time.Second))

// CheckTTL reports a time to live too long to send.
func CheckTTL(seconds int64) error {
	if seconds > MaxTTL {
		return fmt.Errorf("%w: the time to live is at most %d seconds", ErrBadRequest, MaxTTL)
	}

	return nil
}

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

	if w.TTL != nil {
		if err := CheckTTL(*w.TTL); err != nil {
			return err
		}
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
// spaces, "double quoted" with backslash escapes (\n, \t, \xHH…) or
// 'single quoted' with \' for a quote. A closing quote must end the word.
func ParseCommand(line string) ([]string, error) {
	var args []string

	bad := func(msg string) ([]string, error) { return nil, fmt.Errorf("%w: %s", ErrBadRequest, msg) }
	b := []byte(line)

	for i := 0; i < len(b); {
		for i < len(b) && isSpace(b[i]) {
			i++
		}

		if i == len(b) {
			break
		}

		var cur []byte

		for i < len(b) && !isSpace(b[i]) {
			switch b[i] {
			case '"':
				i++

				for {
					if i == len(b) {
						return bad("unclosed quote in the command")
					}

					c := b[i]
					if c == '"' {
						i++

						break
					}

					if c == '\\' && i+1 < len(b) {
						i++

						switch e := b[i]; e {
						case 'n':
							cur = append(cur, '\n')
						case 'r':
							cur = append(cur, '\r')
						case 't':
							cur = append(cur, '\t')
						case 'b':
							cur = append(cur, '\b')
						case 'a':
							cur = append(cur, '\a')
						case 'x':
							if i+2 < len(b) && isHex(b[i+1]) && isHex(b[i+2]) {
								cur = append(cur, unhex(b[i+1])<<4|unhex(b[i+2]))
								i += 2
							} else {
								cur = append(cur, 'x')
							}
						default:
							cur = append(cur, e)
						}

						i++

						continue
					}

					cur = append(cur, c)
					i++
				}

				if i < len(b) && !isSpace(b[i]) {
					return bad("a closing quote must be followed by a space")
				}
			case '\'':
				i++

				for {
					if i == len(b) {
						return bad("unclosed quote in the command")
					}

					c := b[i]
					if c == '\'' {
						i++

						break
					}

					if c == '\\' && i+1 < len(b) && b[i+1] == '\'' {
						cur = append(cur, '\'')
						i += 2

						continue
					}

					cur = append(cur, c)
					i++
				}

				if i < len(b) && !isSpace(b[i]) {
					return bad("a closing quote must be followed by a space")
				}
			default:
				cur = append(cur, b[i])
				i++
			}
		}

		args = append(args, string(cur))
	}

	if len(args) == 0 {
		return bad("command is required")
	}

	return args, nil
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}

	return c - '0'
}

// text is s as a JSON string when it is UTF-8.
func text(s string) (string, bool) {
	return s, utf8.ValidString(s)
}
