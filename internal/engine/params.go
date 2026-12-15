package engine

import (
	"fmt"
	"strings"

	"github.com/rakunlabs/dataport/internal/store"
)

// paramDeny lists, per database type, the parameters the "params" option may
// not set: dataport sets them, other fields do, or they name files on this
// server.
var paramDeny = map[string][]string{
	"postgres": {"host", "hostaddr", "port", "user", "password", "dbname", "database",
		"passfile", "service", "servicefile", "sslrootcert", "sslcert", "sslkey", "sslpassword",
		"default_query_exec_mode", "statement_cache_capacity", "description_cache_capacity"},
	"mssql": {"server", "data source", "address", "addr", "network address", "user id", "user", "uid", "password", "pwd",
		"port", "protocol", "pipe", "certificate", "servercertificate", "server certificate", "hostnameincertificate",
		"host name in certificate", "failoverpartner", "failover partner", "failoverport", "failoverpartnerspn",
		"failover partner spn", "serverspn", "server spn", "log", "krb5-configfile", "krb5-keytabfile",
		"krb5-credcachefile", "krb5-realm", "krb5-username"},
	// MySQL takes the parameters as session variables, set at connect.
	"mysql":   {"time_zone", "sql_log_bin"},
	"mariadb": {"time_zone", "sql_log_bin"},
}

// checkParams reports a "params" option the database type does not take.
func checkParams(c *store.Connection) error {
	if strings.TrimSpace(c.Options["params"]) == "" {
		return nil
	}

	deny, ok := paramDeny[c.DBType]
	if !ok {
		return fmt.Errorf("%s connections take no extra parameters", c.DBType)
	}

	_, err := extraParams(c.Options, deny...)

	return err
}

// extraParams reads the "params" option: driver parameters the form has no
// field for, one key=value per line or joined by &. Keys in deny, compared
// without case, are refused: they are set by dataport or by other fields.
func extraParams(c map[string]string, deny ...string) ([][2]string, error) {
	raw := strings.TrimSpace(c["params"])
	if raw == "" {
		return nil, nil
	}

	var out [][2]string

	for _, line := range strings.FieldsFunc(raw, func(r rune) bool { return r == '\n' || r == '\r' || r == '&' }) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)

		if !ok || k == "" {
			return nil, fmt.Errorf("connection parameter %q is not key=value", line)
		}

		for _, d := range deny {
			if strings.EqualFold(k, d) {
				return nil, fmt.Errorf("connection parameter %q cannot be set here", k)
			}
		}

		out = append(out, [2]string{k, v})
	}

	return out, nil
}
