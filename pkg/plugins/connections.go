package plugins

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// Connections are saved connections with their credentials, by conn_id.
type Connections map[string]Connection

// Connection is a saved connection as a plugin gets it.
type Connection struct {
	Type     string `json:"type"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	Schema   string `json:"schema,omitempty"`
	Login    string `json:"login,omitempty"`
	Password string `json:"password,omitempty"`
	// Extra is the JSON object with what the other fields have no place for.
	Extra json.RawMessage `json:"extra,omitempty"`
	// HostKey is the key an SFTP server must present.
	HostKey string `json:"host_key,omitempty"`
}

// ConnectionIDs are the saved connections that a plugin's node names: the
// one in conn_id, and the list in connections.
func ConnectionIDs(config map[string]any) []string {
	var ids []string
	if id, _ := config["conn_id"].(string); id != "" {
		ids = append(ids, id)
	}
	list, _ := config["connections"].([]any)
	for _, v := range list {
		if id, _ := v.(string); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func connectionsOf(ctx extensions.ExecutionContext) (Connections, error) {
	ids := ConnectionIDs(ctx.Config)
	if len(ids) == 0 {
		return nil, nil
	}
	if ctx.Connection == nil {
		return nil, errors.New("the node names a connection, and this host has no saved connections")
	}
	connections := make(Connections, len(ids))
	for _, id := range ids {
		if _, ok := connections[id]; ok {
			continue
		}
		c, err := ctx.Connection(id)
		if err != nil {
			return nil, err
		}
		if c.Extra != "" && !json.Valid([]byte(c.Extra)) {
			return nil, fmt.Errorf("connection %q: its extra is not JSON", id)
		}
		connections[id] = Connection{
			Type: string(c.Type), Host: c.Host, Port: c.Port, Schema: c.Schema,
			Login: c.Login, Password: c.Password, Extra: json.RawMessage(c.Extra), HostKey: c.HostKey,
		}
	}
	return connections, nil
}
