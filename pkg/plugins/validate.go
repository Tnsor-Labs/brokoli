package plugins

import (
	"context"
	"errors"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// ValidatesNodes implements extensions.NodeValidator.
func (m *Manager) ValidatesNodes(nodeType string) bool {
	man := m.Resolve(nodeType)
	if man == nil {
		return false
	}
	decl := man.nodeType(nodeType)
	return decl != nil && decl.Validates
}

// ValidateNodes implements extensions.NodeValidator. It starts each plugin
// once, with all of its nodes. A plugin that fails does not keep the others
// from being asked.
func (m *Manager) ValidateNodes(ctx context.Context, nodes []extensions.NodeConfig) ([]extensions.NodeProblem, error) {
	var order []string
	byPlugin := map[string][]extensions.NodeConfig{}
	for _, n := range nodes {
		man := m.Resolve(n.Type)
		if man == nil {
			continue // removed since ValidatesNodes was asked
		}
		if byPlugin[man.Name] == nil {
			order = append(order, man.Name)
		}
		byPlugin[man.Name] = append(byPlugin[man.Name], n)
	}
	var problems []extensions.NodeProblem
	var errs []error
	for _, name := range order {
		nodes := byPlugin[name]
		inv, err := m.call(extensions.ExecutionContext{Context: ctx, NodeType: nodes[0].Type})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		found, err := inv.runner.Validate(inv.ctx, nodes)
		problems = append(problems, found...)
		errs = append(errs, err)
	}
	return problems, errors.Join(errs...)
}
