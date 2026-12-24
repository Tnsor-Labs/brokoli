package models

import (
	"encoding/json"
	"fmt"
	"strings"
)

// connectionNeedsHost says, for every known type, whether a connection of it
// says where to go in Host. The storage types and BigQuery do so in Extra; an
// http connection may only carry the credentials for a node that has the
// whole URL.
var connectionNeedsHost = map[ConnectionType]bool{
	ConnTypePostgres: true, ConnTypeRedshift: true, ConnTypeMySQL: true, ConnTypeMSSQL: true, ConnTypeOracle: true,
	ConnTypeClickHouse: true, ConnTypeSnowflake: true, ConnTypeDatabricks: true, ConnTypeFlightSQL: true,
	ConnTypeSQLite: true, ConnTypeSFTP: true,
	ConnTypeBigQuery: false, ConnTypeS3: false, ConnTypeGCS: false, ConnTypeAzureBlob: false, ConnTypeHTTP: false, ConnTypeGeneric: false,
}

// Problem reports what in the connection's fields cannot work, or "". It
// connects to nothing. Extra is checked when it is the text the user entered,
// so call it before that is encrypted.
func (c *Connection) Problem() string {
	needsHost, known := connectionNeedsHost[c.Type]
	switch {
	case !known:
		return fmt.Sprintf("unknown connection type %q; use generic for a system without a type of its own", c.Type)
	case needsHost && strings.TrimSpace(c.Host) == "" && c.Type == ConnTypeSQLite:
		return "a sqlite connection needs the path of its file, in host"
	case needsHost && strings.TrimSpace(c.Host) == "":
		return fmt.Sprintf("a %s connection needs a host", c.Type)
	case c.Port < 0 || c.Port > 65535:
		return fmt.Sprintf("port %d is not between 1 and 65535", c.Port)
	case c.MaxConcurrent < 0:
		return "max_concurrent cannot be negative; 0 is no limit"
	}
	if extra := strings.TrimSpace(c.Extra); extra != "" && c.Type != ConnTypeGeneric {
		var settings map[string]any
		if json.Unmarshal([]byte(extra), &settings) != nil || settings == nil {
			return `extra must be a JSON object, such as {"key": "value"}`
		}
	}
	return ""
}
