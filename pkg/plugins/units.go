package plugins

import (
	"fmt"

	"github.com/Tnsor-Labs/brokoli/extensions"
)

// Manager reads a source in units when its plugin can plan them (ADR-013).
var (
	_ extensions.UnitReader     = (*Manager)(nil)
	_ extensions.UnitDispatcher = (*Manager)(nil)
)

// capability is what a worker with this plugin advertises. The version is
// part of it, so that a unit is read by the code that planned it.
func (m *Manifest) capability() string { return "plugin:" + m.Name + "@" + m.Version }

// UnitCapability is the capability of the plugin that has nodeType.
func (m *Manager) UnitCapability(nodeType string) string {
	if man := m.Resolve(nodeType); man != nil {
		return man.capability()
	}
	return ""
}

// Capabilities has one entry for each installed plugin.
func (m *Manager) Capabilities() []string {
	var caps []string
	for _, man := range m.List() {
		caps = append(caps, man.capability())
	}
	return caps
}

// PlansUnits reports whether the installed plugin declares supports_plan for
// nodeType.
func (m *Manager) PlansUnits(nodeType string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	man := m.nodeTypes[nodeType]
	if man == nil {
		return false
	}
	decl := man.nodeType(nodeType)
	return decl != nil && decl.Kind == KindSource && decl.SupportsPlan
}

// PlanUnits asks the plugin to divide the node's stream, starting from the
// cursor of the last successful run.
func (m *Manager) PlanUnits(ctx extensions.ExecutionContext) (*extensions.UnitPlan, error) {
	inv, err := m.invocation(ctx)
	if err != nil {
		return nil, err
	}
	if err := inv.connect(ctx); err != nil {
		return nil, err
	}
	plan := &extensions.UnitPlan{State: m.cursor(ctx, inv.stream, inv.log).load()}
	res, err := inv.runner.Plan(inv.ctx, inv.cfg, inv.stream, plan.State)
	if err == nil {
		plan.NextState = res.State
		plan.Units, err = plannedUnits(res.WorkUnits)
	}
	plan.Logs = inv.logs
	if err != nil {
		return plan, fmt.Errorf("plugin %s: plan: %w", inv.man.Name, err)
	}
	return plan, nil
}

// plannedUnits checks that every unit has an id of its own: a retry finds a
// unit's rows by it.
func plannedUnits(planned []WorkUnit) ([]extensions.Unit, error) {
	units := make([]extensions.Unit, 0, len(planned))
	seen := make(map[string]bool, len(planned))
	for i, u := range planned {
		switch {
		case u.UnitID == "":
			return nil, fmt.Errorf("unit %d has no unit_id", i+1)
		case seen[u.UnitID]:
			return nil, fmt.Errorf("two units have the unit_id %q", u.UnitID)
		}
		seen[u.UnitID] = true
		units = append(units, extensions.Unit{ID: u.UnitID, Label: u.Label, Params: u.Params})
	}
	return units, nil
}

// ReadUnit reads one planned unit. Calls for different units may overlap.
func (m *Manager) ReadUnit(ctx extensions.ExecutionContext, plan *extensions.UnitPlan, unit extensions.Unit) (*extensions.ExecutionResult, error) {
	inv, err := m.invocation(ctx)
	if err != nil {
		return nil, err
	}
	if err := inv.connect(ctx); err != nil {
		return nil, err
	}
	params := unit.Params
	if params == nil {
		// Left out, the plugin would read the whole stream, once per unit.
		return nil, fmt.Errorf("plugin %s: unit %q has no params to read it by", inv.man.Name, unit.ID)
	}
	res, err := inv.runner.ReadUnit(inv.ctx, inv.cfg, inv.stream, plan.State, params)
	if err != nil {
		return &extensions.ExecutionResult{Logs: inv.logs}, err
	}
	if len(res.State) > 0 && len(plan.NextState) == 0 {
		inv.log(fmt.Sprintf("[warn] unit %q returned incremental state, which covers one unit and not the stream; it is not stored. The plugin's plan has to return it", unit.ID))
	}
	return inv.result(res), nil
}

// CompleteUnits keeps the cursor the plan returned, now that every unit has
// been read. It applies when the run succeeds.
func (m *Manager) CompleteUnits(ctx extensions.ExecutionContext, plan *extensions.UnitPlan) ([]string, error) {
	inv, err := m.invocation(ctx)
	if err != nil {
		return nil, err
	}
	m.cursor(ctx, inv.stream, inv.log).stage(inv.man.Name, plan.NextState)
	return inv.logs, nil
}
