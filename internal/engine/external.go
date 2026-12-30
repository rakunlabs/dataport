package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/rakunlabs/dataport/internal/store"
)

// External databases do not speak SQL, such as vector, document and key-value stores. A package of
// their own serves them (internal/datastore); the engine only knows enough
// for their connections to share the settings, the access rules and the
// connection test of the SQL ones. The SQL features refuse them.

// Database kinds, which decide the workspace a connection opens in.
const (
	KindSQL      = "sql"
	KindVector   = "vector"
	KindDocument = "document"
	KindKeyValue = "keyvalue"
	// KindHTTP is a REST API, which only notebook cells use.
	KindHTTP = "http"
)

// External describes a database type served outside the engine.
type External struct {
	Type        string
	Kind        string
	DefaultPort int
	// HostOptional is set for cloud services with a fixed address.
	HostOptional bool
	// Params is set when the "params" option takes extra driver parameters.
	Params bool
	// Check reports the first setting the type cannot work without, beyond
	// the host every network database needs.
	Check func(c *store.Connection) error
	// Test reaches the database once with c, whose proxy is decrypted.
	Test func(ctx context.Context, c *store.Connection, password string) error
}

var externals = map[string]External{}

// RegisterExternal adds a database type served outside the engine.
func RegisterExternal(e External) {
	externals[e.Type] = e
	proxyDrivers[e.Type] = true
}

// ExternalOf returns the external type dbType names.
func ExternalOf(dbType string) (External, bool) {
	e, ok := externals[dbType]

	return e, ok
}

// KindOf is the kind of a database type: sql for the engine's drivers.
func KindOf(dbType string) string {
	if e, ok := externals[dbType]; ok {
		return e.Kind
	}

	return KindSQL
}

// ErrNotSQL is returned by the SQL features for an external database.
var ErrNotSQL = errors.New("this database does not run SQL")

func notSQL(dbType string) error {
	return fmt.Errorf("%w: %s", ErrNotSQL, dbType)
}

func checkExternal(e External, c *store.Connection) error {
	if strings.TrimSpace(c.Host) == "" && !e.HostOptional {
		return errors.New("host is required")
	}

	if e.Check != nil {
		return e.Check(c)
	}

	return nil
}

func externalInfos() []DriverInfo {
	list := make([]DriverInfo, 0, len(externals))
	for _, e := range externals {
		list = append(list, DriverInfo{Type: e.Type, Kind: e.Kind, DefaultPort: e.DefaultPort, Target: TargetNetwork, Available: true, Proxy: true, HostOptional: e.HostOptional, Params: e.Params})
	}

	slices.SortFunc(list, func(a, b DriverInfo) int { return strings.Compare(a.Type, b.Type) })

	return list
}

// HTTPClient is the HTTP client of a connection: through its proxy when it
// has one, which must be decrypted into ProxyURL already.
func HTTPClient(c *store.Connection) (*http.Client, error) {
	dial, err := dialer(c)
	if err != nil {
		return nil, err
	}

	if dial == nil {
		if t, ok := http.DefaultTransport.(*http.Transport); ok {
			return &http.Client{Transport: t.Clone()}, nil
		}

		return &http.Client{}, nil
	}

	return httpClient(dial), nil
}

// Dialer is how c reaches its database through its proxy, which must be
// decrypted into ProxyURL already; nil without a proxy.
func Dialer(c *store.Connection) (DialFunc, error) {
	return dialer(c)
}

// Unseal is c with its encrypted proxy readable by HTTPClient.
func (m *Manager) Unseal(c *store.Connection) (*store.Connection, error) {
	return m.withProxy(c)
}
