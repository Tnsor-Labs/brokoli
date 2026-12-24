package engine

import (
	"testing"

	"github.com/Tnsor-Labs/brokoli/models"
)

func TestNodeUsesConnectionAndVariable(t *testing.T) {
	group := func(inner map[string]any) map[string]any {
		return map[string]any{"nodes": []any{map[string]any{"id": "in", "config": inner}}}
	}
	for name, tc := range map[string]struct {
		config    map[string]any
		conn, key bool
	}{
		"its connection":     {config: map[string]any{"conn_id": "db"}, conn: true},
		"migrate source":     {config: map[string]any{"source_conn_id": "db", "dest_conn_id": "other"}, conn: true},
		"migrate dest":       {config: map[string]any{"source_conn_id": "other", "dest_conn_id": "db"}, conn: true},
		"pool":               {config: map[string]any{"conn_id": "other", "pool": "db"}, conn: true},
		"inside a group":     {config: group(map[string]any{"conn_id": "db", "table": "${var.db}"}), conn: true, key: true},
		"a value, not a ref": {config: map[string]any{"conn_id": "db2", "table": "db", "sql": "var.db"}},
		"variable":           {config: map[string]any{"path": "in/${var.db}.csv"}, key: true},
		"filtered variable":  {config: map[string]any{"path": "${var.db|date:YYYY}"}, key: true},
		"nested variable":    {config: map[string]any{"headers": map[string]any{"X": "${var.db}"}}, key: true},
		"longer name":        {config: map[string]any{"path": "${var.db_name}"}},
		"no config":          {},
	} {
		n := models.Node{Config: tc.config}
		if conn, key := NodeUsesConnection(n, "db"), NodeUsesVariable(n, "db"); conn != tc.conn || key != tc.key {
			t.Errorf("%s: uses connection %v, variable %v; want %v, %v", name, conn, key, tc.conn, tc.key)
		}
	}
}
