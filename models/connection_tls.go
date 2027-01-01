package models

import (
	"net/url"
	"os"
	"strconv"
)

// tlsOptions has, for each type whose driver does not encrypt unless it is
// told to, the option that decides it and what is added where a connection says
// nothing about it. The defaults encrypt, and check the server's certificate
// only where the driver has no other way, like sslmode=require.
var tlsOptions = map[ConnectionType]struct {
	option   string
	defaults url.Values
}{
	ConnTypePostgres:   {"sslmode", url.Values{"sslmode": {"require"}}},
	ConnTypeRedshift:   {"sslmode", url.Values{"sslmode": {"require"}}},
	ConnTypeMySQL:      {"tls", url.Values{"tls": {"skip-verify"}}},
	ConnTypeMSSQL:      {"encrypt", url.Values{"encrypt": {"true"}, "TrustServerCertificate": {"true"}}},
	ConnTypeClickHouse: {"secure", url.Values{"secure": {"true"}}},
}

// TLSOption is the option that turns encryption on for this type of
// connection, and the value to give it. Both are empty for a type that always
// encrypts, or whose driver has no such option.
func (c *Connection) TLSOption() (option, value string) {
	t := tlsOptions[c.Type]
	return t.option, t.defaults.Get(t.option)
}

// TLSByDefault reports whether this connection is encrypted because the
// operator asked for it with BROKOLI_CONNECTIONS_TLS_BY_DEFAULT, and not because
// the connection says so. A value that cannot be read counts as asked for: the
// connection then fails where the server has no TLS, and is not open unnoticed.
func (c *Connection) TLSByDefault() bool {
	return c.tlsByDefault(c.ownDriverOptions())
}

func (c *Connection) tlsByDefault(own url.Values) bool {
	t, ok := tlsOptions[c.Type]
	if !ok || own.Has(t.option) {
		return false
	}
	asked := os.Getenv("BROKOLI_CONNECTIONS_TLS_BY_DEFAULT")
	on, err := strconv.ParseBool(asked)
	return asked != "" && (on || err != nil)
}

// withTLSDefault is opts with encryption turned on, if it is the default here.
func (c *Connection) withTLSDefault(opts url.Values) url.Values {
	if !c.tlsByDefault(opts) {
		return opts
	}
	if opts == nil {
		opts = url.Values{}
	}
	for option, value := range tlsOptions[c.Type].defaults {
		if !opts.Has(option) {
			opts[option] = value
		}
	}
	return opts
}
