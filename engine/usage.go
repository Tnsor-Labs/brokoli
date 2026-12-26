package engine

import (
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/plugins"
)

// NodeUsesConnection reports whether a node, or one inside the group it is,
// names the connection: to connect with, or as the pool it takes a slot of.
func NodeUsesConnection(n models.Node, connID string) bool {
	return namesConnection(n.Config, connID) ||
		slices.ContainsFunc(n.Nodes, func(inner models.Node) bool { return NodeUsesConnection(inner, connID) })
}

func namesConnection(v any, connID string) bool {
	switch v := v.(type) {
	case map[string]any:
		for _, key := range []string{"conn_id", "source_conn_id", "dest_conn_id", "pool"} {
			if v[key] == any(connID) {
				return true
			}
		}
		if slices.Contains(plugins.ConnectionIDs(v), connID) {
			return true
		}
		for _, inner := range v {
			if namesConnection(inner, connID) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(v, func(inner any) bool { return namesConnection(inner, connID) })
	}
	return false
}

// NodeUsesVariable reports whether a ${var.key} reference to the variable,
// with or without filters, is anywhere in the config of a node, or of one
// inside the group it is.
func NodeUsesVariable(n models.Node, key string) bool {
	var b strings.Builder
	writeTemplateStrings(n.Config, &b)
	return slices.Contains(templateVarNames(b.String()), key) ||
		slices.ContainsFunc(n.Nodes, func(inner models.Node) bool { return NodeUsesVariable(inner, key) })
}
