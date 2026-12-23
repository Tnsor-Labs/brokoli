package models

import (
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ConnectionType identifies the kind of external system.
type ConnectionType string

const (
	ConnTypePostgres   ConnectionType = "postgres"
	ConnTypeMySQL      ConnectionType = "mysql"
	ConnTypeSQLite     ConnectionType = "sqlite"
	ConnTypeHTTP       ConnectionType = "http"
	ConnTypeSFTP       ConnectionType = "sftp"
	ConnTypeS3         ConnectionType = "s3"
	ConnTypeSnowflake  ConnectionType = "snowflake"
	ConnTypeRedshift   ConnectionType = "redshift"
	ConnTypeBigQuery   ConnectionType = "bigquery"
	ConnTypeAzureBlob  ConnectionType = "azure_blob"
	ConnTypeGCS        ConnectionType = "gcs"
	ConnTypeDatabricks ConnectionType = "databricks"
	ConnTypeOracle     ConnectionType = "oracle"
	ConnTypeMSSQL      ConnectionType = "mssql"
	ConnTypeClickHouse ConnectionType = "clickhouse"
	ConnTypeFlightSQL  ConnectionType = "flightsql"
	ConnTypeGeneric    ConnectionType = "generic"
)

// Connection stores credentials and config for an external system.
// Sensitive fields (password, extra) are stored as credential references
// pointing to external secret stores (env://, vault://, k8s://, encrypted://).
// The plaintext Password/Extra fields are only populated in-memory after
// the secrets resolver resolves the refs at execution time.
type Connection struct {
	ID          string         `json:"id"`
	ConnID      string         `json:"conn_id"` // human-readable slug, e.g. "prod_postgres"
	Type        ConnectionType `json:"type"`
	Description string         `json:"description"`
	Host        string         `json:"host"`
	Port        int            `json:"port,omitempty"`
	Schema      string         `json:"schema"` // database name or path
	Login       string         `json:"login"`
	Password    string         `json:"password,omitempty"`     // resolved plaintext (in-memory only, never persisted)
	Extra       string         `json:"extra,omitempty"`        // resolved plaintext (in-memory only, never persisted)
	PasswordRef string         `json:"password_ref,omitempty"` // credential ref: env://VAR, vault://path#key, k8s://ns/secret/key, encrypted://...
	ExtraRef    string         `json:"extra_ref,omitempty"`    // credential ref for extra/type-specific fields
	// DriverIdentity pins the verified native ADBC artifact used by this connection.
	// It is metadata, not a credential, and is safe to persist and return.
	DriverIdentity *DriverIdentity `json:"driver_identity,omitempty"`
	// HostKey is the key an SFTP server must present: a fingerprint, a public
	// key line or a known_hosts line. It is public, so unlike Extra it is
	// stored as it is and returned.
	HostKey string `json:"host_key,omitempty"`
	// SkipHostKeyCheck accepts any host key.
	SkipHostKeyCheck bool `json:"insecure_skip_host_key_check,omitempty"`
	// MaxConcurrent bounds how many node executions may hold this
	// connection at once (#398, Airflow-pools shape): a node resolving
	// this conn_id acquires a slot for the duration of its execution,
	// blocking -- visibly, in the run log -- when the pool is full.
	// PER ENGINE INSTANCE in this release: the budget is an in-process
	// semaphore, so a multi-instance deployment multiplies it by the
	// instance count. 0 = unlimited, today's behavior exactly.
	MaxConcurrent int       `json:"max_concurrent,omitempty"`
	WorkspaceID   string    `json:"workspace_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// HasCredentialRefs returns true if the connection uses external secret references.
func (c *Connection) HasCredentialRefs() bool {
	return c.PasswordRef != "" || c.ExtraRef != ""
}

// driverOptionKeys lists, per connection type, the driver parameters an
// operator may set through the connection's Extra blob. It is an allowlist of
// KEYS, not of values: the keys are restricted because libpq and the MySQL
// driver both accept connection parameters that would otherwise let an Extra
// blob override the host, user, or database the connection record declares.
// The VALUES are passed to the driver verbatim and the driver validates them,
// so a misspelled "sslmode" value fails the connection loudly instead of being
// dropped and silently downgrading to an unencrypted link.
var driverOptionKeys = map[ConnectionType][]string{
	ConnTypeClickHouse: {
		// clickhouse-go's own query parameters. "secure" turns TLS on;
		// there is deliberately no skip_verify here -- an operator who
		// needs a private CA configures the host trust store rather than
		// being offered a silent verification bypass.
		"secure", "dial_timeout", "read_timeout", "compress",
	},
	ConnTypePostgres: {
		"sslmode", "sslrootcert", "sslcert", "sslkey",
		"application_name", "connect_timeout", "target_session_attrs",
	},
	ConnTypeRedshift: {
		"sslmode", "sslrootcert", "sslcert", "sslkey",
		"application_name", "connect_timeout",
	},
	ConnTypeMySQL: {
		"tls", "charset", "collation", "parseTime", "loc",
		"timeout", "readTimeout", "writeTimeout",
		// interpolateParams trades a round trip per statement for
		// client-side escaping (the driver refuses it under the multibyte
		// charsets where that is unsafe); maxAllowedPacket is what a large
		// batched INSERT runs into; clientFoundRows changes RowsAffected
		// from rows-changed to rows-matched, which some callers need.
		"interpolateParams", "maxAllowedPacket", "clientFoundRows",
		// multiStatements is deliberately absent. Generated SQL is
		// interpolated, not parameter-bound, so escaping carries the whole
		// injection risk -- and multiStatements converts any escaping defect
		// from a corrupted value into arbitrary statement execution. It
		// stays out until parameters are bound.
	},
	ConnTypeMSSQL: {
		"encrypt", "TrustServerCertificate", "hostNameInCertificate",
		"connection timeout", "dial timeout", "app name",
	},
	ConnTypeOracle: {
		"sid", "instance name", "ssl", "ssl verify",
		"connect timeout", "encryption", "data integrity",
		// "wallet" is deliberately absent: it is a directory on the
		// worker that go-ora reads, so a connection could point it at
		// another workspace's wallet. Wallets wait for a way to supply
		// them per connection.
	},
	ConnTypeSnowflake: {
		"warehouse", "role", "authenticator", "loginTimeout", "application",
	},
	ConnTypeDatabricks: {
		"catalog", "schema", "maxRows", "timeout", "userAgentEntry",
		"useCloudFetch", "maxDownloadThreads", "useArrowNativeDecimal",
	},
}

// ExtraIsDriverOptions reports whether this type's Extra blob holds driver
// parameters (sslmode and the like, per driverOptionKeys) rather than
// credentials. Only then is it safe to keep when the connection is pointed
// at a different server.
func (c *Connection) ExtraIsDriverOptions() bool {
	_, ok := driverOptionKeys[c.Type]
	return ok
}

// driverOptions returns the driver parameters this connection carries in its
// Extra blob, keyed and ordered so the resulting URI is deterministic. Extra
// is expected to hold decrypted JSON by the time this runs (the connection
// resolver resolves credential refs first); anything that is not a JSON object
// yields no options rather than an error, because a connection with an
// unreadable Extra should still connect with its declared host and credentials.
func (c *Connection) driverOptions() url.Values {
	allowed := driverOptionKeys[c.Type]
	if len(allowed) == 0 || strings.TrimSpace(c.Extra) == "" {
		return nil
	}
	var extra map[string]interface{}
	if err := json.Unmarshal([]byte(c.Extra), &extra); err != nil {
		return nil
	}
	opts := url.Values{}
	for _, key := range allowed {
		raw, ok := extra[key]
		if !ok {
			continue
		}
		var val string
		switch v := raw.(type) {
		case string:
			val = v
		case bool:
			val = strconv.FormatBool(v)
		case float64:
			// JSON numbers decode as float64; keep integers integral so
			// connect_timeout=10 does not reach the driver as "10".
			if v == float64(int64(v)) {
				val = strconv.FormatInt(int64(v), 10)
			} else {
				val = strconv.FormatFloat(v, 'f', -1, 64)
			}
		default:
			continue
		}
		if val != "" {
			opts.Set(key, val)
		}
	}
	if len(opts) == 0 {
		return nil
	}
	return opts
}

// encodeOptions renders driver options as a query string with keys in a
// stable order. url.Values.Encode already sorts, but MySQL's DSN parser and
// the SQL Server driver both accept keys containing spaces, so the encoding
// goes through url.Values to keep escaping correct.
func encodeOptions(opts url.Values) string {
	if len(opts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(opts))
	for k := range opts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(k))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(opts.Get(k)))
	}
	return b.String()
}

// userinfo builds the credential half of a URI, escaping the login and
// password so a credential containing ":", "@", or "/" cannot alter which
// host the URI points at.
func (c *Connection) userinfo() *url.Userinfo {
	if c.Login == "" {
		return nil
	}
	if c.Password != "" {
		return url.UserPassword(c.Login, c.Password)
	}
	return url.User(c.Login)
}

// hostPort returns host:port, or bare host when no port is set, letting the
// driver apply its own default.
func (c *Connection) hostPort(defaultPort int) string {
	port := c.Port
	if port == 0 {
		port = defaultPort
	}
	if port > 0 {
		return c.Host + ":" + strconv.Itoa(port)
	}
	return c.Host
}

// BuildsURI reports whether this connection type has a URI representation.
// This includes transports such as HTTP, SFTP, and S3; it does not claim that
// the URI can be handed to a database driver.
func (c *Connection) BuildsURI() bool {
	switch c.Type {
	case ConnTypePostgres, ConnTypeRedshift, ConnTypeMySQL, ConnTypeSQLite,
		ConnTypeMSSQL, ConnTypeOracle, ConnTypeSnowflake, ConnTypeDatabricks, ConnTypeClickHouse,
		ConnTypeBigQuery, ConnTypeFlightSQL, ConnTypeHTTP, ConnTypeSFTP, ConnTypeS3:
		return true
	default:
		return false
	}
}

// IsDatabase reports whether this connection type has a database driver in
// this build. Keep this separate from BuildsURI: API and file transports also
// have URI representations, but database nodes must refuse them by name.
func (c *Connection) IsDatabase() bool {
	switch c.Type {
	case ConnTypePostgres, ConnTypeRedshift, ConnTypeMySQL, ConnTypeSQLite, ConnTypeMSSQL, ConnTypeSnowflake, ConnTypeOracle, ConnTypeDatabricks, ConnTypeClickHouse, ConnTypeBigQuery:
		return true
	default:
		return false
	}
}

// BuildURI constructs a connection URI from the connection fields.
//
// This is the only URI builder in the codebase. It is deliberately the single
// implementation: the engine previously carried a second one that supported
// Redshift and SQL Server and pinned sslmode=require, but nothing ever called
// it, so those connection types fell through to a bare hostname and no
// Postgres connection ever asked for TLS.
//
// Driver options come from the connection's Extra blob (see driverOptionKeys).
// No option is applied by default, including sslmode: libpq's own default of
// "prefer" is what an unconfigured connection gets, and an operator who needs
// a guarantee sets sslmode explicitly.
func (c *Connection) BuildURI() string {
	opts := c.driverOptions()

	switch c.Type {
	case ConnTypePostgres, ConnTypeRedshift:
		scheme, defPort := "postgres", 5432
		if c.Type == ConnTypeRedshift {
			scheme, defPort = "redshift", 5439
		}
		u := &url.URL{Scheme: scheme, User: c.userinfo(), Host: c.hostPort(defPort)}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		u.RawQuery = encodeOptions(opts)
		return u.String()

	case ConnTypeClickHouse:
		// clickhouse-go parses its DSN with url.Parse and unescapes the
		// userinfo, so the percent-encoding url.UserPassword applies is
		// correct here -- the opposite of the MySQL case below, and the
		// reason this uses the URL form (proven by the hostile-credential
		// test against the live server).
		u := &url.URL{Scheme: "clickhouse", User: c.userinfo(), Host: c.hostPort(9000)}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		u.RawQuery = encodeOptions(opts)
		return u.String()

	case ConnTypeMySQL:
		// MySQL DSN format: user:password@tcp(host:port)/dbname
		//
		// Assembled by concatenation rather than through net/url, because
		// go-sql-driver reads the user and password verbatim — it unescapes
		// only the database name and the query parameters. Building this with
		// url.URL percent-encoded the credentials, so an operator whose
		// password contained "@" had "%40" sent to MySQL and authentication
		// failed with nothing to suggest why.
		//
		// The driver's own parse is what makes raw credentials safe here: it
		// takes the LAST "/" as the database separator, the LAST "@" before
		// it as the credential separator, and the FIRST ":" as the
		// user/password split. So a password may contain "@", "/", ":", "#",
		// "%" or a space. A username containing ":" cannot be expressed in
		// this DSN form by anyone, and is the one case this does not carry.
		//
		// The query string keeps its encoding, since the driver does unescape
		// parameters.
		var b strings.Builder
		b.WriteString("mysql://")
		if c.Login != "" {
			b.WriteString(c.Login)
			if c.Password != "" {
				b.WriteString(":")
				b.WriteString(c.Password)
			}
			b.WriteString("@")
		}
		b.WriteString("tcp(")
		b.WriteString(c.hostPort(3306))
		b.WriteString(")")
		if c.Schema != "" {
			b.WriteString("/")
			b.WriteString(c.Schema)
		}
		if q := encodeOptions(opts); q != "" {
			b.WriteString("?")
			b.WriteString(q)
		}
		return b.String()

	case ConnTypeMSSQL:
		u := &url.URL{Scheme: "sqlserver", User: c.userinfo(), Host: c.hostPort(1433)}
		q := url.Values{}
		for k, v := range opts {
			q[k] = v
		}
		if c.Schema != "" {
			q.Set("database", c.Schema)
		}
		u.RawQuery = encodeOptions(q)
		return u.String()

	case ConnTypeSnowflake:
		// Snowflake DSN: user:password@account/database/schema?warehouse=X
		u := &url.URL{Scheme: "snowflake", User: c.userinfo(), Host: c.Host}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		u.RawQuery = encodeOptions(opts)
		return u.String()

	case ConnTypeOracle:
		// go-ora uses oracle://user:password@host:port/service. The
		// service name is the connection schema; SID and TLS settings
		// remain explicit driver options in Extra.
		u := &url.URL{Scheme: "oracle", User: c.userinfo(), Host: c.hostPort(1521)}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		u.RawQuery = encodeOptions(opts)
		return u.String()

	case ConnTypeDatabricks:
		// The Databricks driver expects token:<PAT>@host:port/http-path.
		// Keep the public URI scheme distinct so the registry can select the
		// driver while the claim strips it before database/sql opens the DSN.
		u := &url.URL{Scheme: "databricks", User: url.UserPassword("token", c.Password), Host: c.hostPort(443)}
		if c.Schema != "" {
			u.Path = c.Schema
			if !strings.HasPrefix(u.Path, "/") {
				u.Path = "/" + u.Path
			}
		}
		u.RawQuery = encodeOptions(opts)
		return u.String()

	case ConnTypeSQLite:
		return c.Host // host is the file path

	case ConnTypeBigQuery:
		// BigQuery's URI names the project and dataset only. Credentials stay
		// in Extra/ExtraRef and are resolved at execution time.
		project, dataset := c.Host, c.Schema
		if parts := strings.SplitN(c.Schema, ".", 2); len(parts) == 2 {
			project, dataset = parts[0], parts[1]
		}
		u := &url.URL{Scheme: "bigquery", Host: project}
		if dataset != "" {
			u.Path = "/" + dataset
		}
		var extra map[string]interface{}
		if json.Unmarshal([]byte(c.Extra), &extra) == nil {
			q := url.Values{}
			for _, key := range []string{"location", "billing_project"} {
				if value, ok := extra[key].(string); ok && value != "" {
					q.Set(key, value)
				}
			}
			u.RawQuery = q.Encode()
		}
		return u.String()

	case ConnTypeFlightSQL:
		// Flight SQL ADBC accepts gRPC URIs directly. It is intentionally not
		// included in IsDatabase: this URI must never be sent to database/sql.
		u := &url.URL{Scheme: "grpc+tcp", Host: c.hostPort(32010)}
		if c.Schema != "" {
			u.Path = "/" + strings.TrimPrefix(c.Schema, "/")
		}
		return u.String()

	case ConnTypeHTTP:
		scheme := "https"
		if c.Port == 80 {
			scheme = "http"
		}
		u := &url.URL{Scheme: scheme, Host: c.Host}
		if c.Port > 0 && c.Port != 80 && c.Port != 443 {
			u.Host = c.Host + ":" + strconv.Itoa(c.Port)
		}
		return u.String()

	case ConnTypeSFTP:
		u := &url.URL{Scheme: "sftp", User: c.userinfo(), Host: c.hostPort(0)}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		return u.String()

	case ConnTypeS3:
		u := &url.URL{Scheme: "s3", Host: c.Host}
		if c.Schema != "" {
			u.Path = "/" + c.Schema
		}
		return u.String()

	default:
		return c.Host
	}
}
