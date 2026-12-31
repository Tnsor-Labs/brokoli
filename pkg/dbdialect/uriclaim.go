package dbdialect

import (
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// URI claims (#361, finishing ADR-024): which backend owns a connection-URI
// scheme, which database/sql driver opens it, and how the URI becomes that
// driver's DSN. This used to be a switch in engine/database.go -- per-backend
// data in a place that was not the backend's, so adding a backend meant
// editing someone else's table. Now a backend states its own claims next to
// the rest of its vocabulary, and the engine's detectDriver/dialectForURI are
// adapters over the registry.
//
// Deliberately NOT claims (recorded here because the fold's honesty is the
// point):
//   - the .db/.sqlite filename suffixes and the schemeless-string Postgres
//     default are heuristics about strings with no scheme to claim; they
//     stay in the adapter, pinned by its mapping tests.

// URIClaim ties one scheme to its backend.
type URIClaim struct {
	// Scheme without the "://", e.g. "postgres".
	Scheme string
	// Driver is the database/sql driver name that opens claimed URIs.
	Driver string
	// Native means the scheme is handled by a non-database/sql backend.
	Native bool
	// Dialect is the registry name statement generation should target.
	Dialect string
	// DSN converts a claimed URI into the driver's DSN. nil means the URI
	// itself is the DSN.
	DSN func(uri string) string
}

// URIClaimer is an optional capability: the schemes a backend owns. Same
// convention as every optional capability here -- absence degrades to the
// engine adapter's own leftovers, never to an error.
type URIClaimer interface {
	URIClaims() []URIClaim
}

// AllURIClaims collects every registered backend's claims, sorted by scheme
// so iteration order (and any message built from it) is deterministic --
// registry map order is not.
func AllURIClaims() []URIClaim {
	var out []URIClaim
	for _, d := range registry {
		if c, ok := d.(URIClaimer); ok {
			out = append(out, c.URIClaims()...)
		}
	}
	// BigQuery is a native backend, so it has no SQL dialect registration.
	out = append(out, URIClaim{Scheme: "bigquery", Native: true})
	sort.Slice(out, func(i, j int) bool { return out[i].Scheme < out[j].Scheme })
	return out
}

// NativeURI reports whether a URI belongs to a native backend rather than a
// database/sql driver. Native backends must be selected before DetectDriver.
func NativeURI(uri string) (URIClaim, bool) {
	for _, c := range AllURIClaims() {
		if c.Native && strings.HasPrefix(uri, c.Scheme+"://") {
			return c, true
		}
	}
	return URIClaim{}, false
}

func stripScheme(scheme string) func(string) string {
	prefix := scheme + "://"
	return func(uri string) string { return strings.TrimPrefix(uri, prefix) }
}

func (postgres) URIClaims() []URIClaim {
	return []URIClaim{
		{Scheme: "postgres", Driver: "pgx", Dialect: "postgres"},
		{Scheme: "postgresql", Driver: "pgx", Dialect: "postgres"},
		// Redshift is Postgres-compatible: convert the scheme, open with
		// pgx, speak postgres.
		{Scheme: "redshift", Driver: "pgx", Dialect: "postgres",
			DSN: func(uri string) string {
				return "postgres://" + strings.TrimPrefix(uri, "redshift://")
			}},
	}
}

func (mysqld) URIClaims() []URIClaim {
	// go-sql-driver wants the DSN without the scheme.
	return []URIClaim{{Scheme: "mysql", Driver: "mysql", Dialect: "mysql", DSN: stripScheme("mysql")}}
}

func (clickhouse) URIClaims() []URIClaim {
	// clickhouse-go accepts the URI itself as its DSN.
	return []URIClaim{{Scheme: "clickhouse", Driver: "clickhouse", Dialect: "clickhouse"}}
}

func (sqlited) URIClaims() []URIClaim {
	strip := stripScheme("sqlite")
	return []URIClaim{{Scheme: "sqlite", Driver: "sqlite", Dialect: "sqlite",
		DSN: func(uri string) string { return SQLiteDSN(strip(uri)) }}}
}

// SQLiteBusyTimeoutMS is how long a SQLite connection waits for another
// writer's lock before failing with SQLITE_BUSY. SQLite's own default is 0,
// so without it two writers to one file, such as the parallel ranges of a
// partitioned migrate (#834), fail the moment they overlap.
//
// It has to outlast what holds the lock: a step that loads a large table in one
// transaction, or several writers that keep taking the lock before this one,
// since SQLite gives nobody a turn. It cannot be longer than an attempt gets to
// stop, because nothing interrupts it: a cancelled step sits it out.
const SQLiteBusyTimeoutMS = 30_000

// SQLiteDSN adds a busy timeout to a SQLite DSN that does not set one. A DSN
// that already names busy_timeout keeps its own value, and one whose query
// does not parse is returned unchanged for the driver to reject as before.
// Nothing else is added: journal mode, for one, persists in the user's file.
func SQLiteDSN(dsn string) string {
	query := ""
	if _, after, ok := strings.Cut(dsn, "?"); ok {
		query = after
	}
	q, err := url.ParseQuery(query)
	if err != nil {
		return dsn
	}
	// The driver matches pragmas this way when it orders them.
	for _, v := range q["_pragma"] {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(v)), "busy_timeout") {
			return dsn
		}
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
		if strings.HasSuffix(dsn, "?") || strings.HasSuffix(dsn, "&") {
			sep = ""
		}
	}
	return dsn + sep + "_pragma=busy_timeout(" + strconv.Itoa(SQLiteBusyTimeoutMS) + ")"
}

func (sqlserver) URIClaims() []URIClaim {
	return []URIClaim{
		{Scheme: "sqlserver", Driver: "sqlserver", Dialect: "sqlserver"},
		{Scheme: "mssql", Driver: "sqlserver", Dialect: "sqlserver"},
	}
}

func (snowflake) URIClaims() []URIClaim {
	return []URIClaim{{
		Scheme: "snowflake",
		// The engine's guarded registration (engine/snowflake.go), not
		// gosnowflake's own "snowflake": that one accepts every DSN
		// parameter the driver knows, including ones that read files.
		Driver:  "brokoli-snowflake",
		Dialect: "snowflake",
		DSN:     stripScheme("snowflake"),
	}}
}

// go-ora parses its DSN as a URL and needs the oracle:// scheme to find the
// host and port: stripped, every connection fails with "missing port in
// address". The URI is the DSN.
func (oracle) URIClaims() []URIClaim {
	return []URIClaim{{Scheme: "oracle", Driver: "oracle", Dialect: "oracle"}}
}

func (databricks) URIClaims() []URIClaim {
	// Not the upstream driver's own "databricks" registration: the engine
	// registers a wrapper that parses the URI itself (so a malformed one
	// cannot echo the token into an error) and dials through the outbound
	// policy. It takes the URI as is.
	return []URIClaim{{Scheme: "databricks", Driver: "brokoli-databricks", Dialect: "databricks"}}
}
