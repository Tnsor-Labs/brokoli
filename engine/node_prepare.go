package engine

import (
	"context"
	"fmt"

	"github.com/Tnsor-Labs/brokoli/models"
)

// preparedNode is a node ready to run: the ${...} references and the
// connection of its config are resolved.
type preparedNode struct {
	models.Node
	// reference is the config before the connection was resolved, so without
	// credentials (see Runner.referenceConfigs).
	reference map[string]any
	// pool names the connection whose max_concurrent budget the node uses
	// while it runs (#398), "" for none. explicitPool: the node names it
	// with `pool`, so it must exist.
	pool         string
	explicitPool bool
}

// prepareNode does what every node needs before it runs, at the top level
// and inside a group. The config it is given is not changed.
func (r *Runner) prepareNode(node models.Node) (preparedNode, error) {
	p := preparedNode{Node: node}
	if node.Config == nil {
		return p, nil
	}
	if r.varCtx != nil {
		p.Config = resolveNodeConfig(r.varCtx, node)
		if err := r.varCtx.unreadableIn(node.Config); err != nil {
			r.log(node.ID, models.LogLevelError, "%v", err)
			return p, fmt.Errorf("node %s: %w", node.Name, err)
		}
	}
	p.reference = p.Config

	// Decided before the resolver rewrites the config: an explicit pool
	// wins, else the conn_id the node resolves.
	if v, ok := p.Config["pool"].(string); ok && v != "" {
		p.pool, p.explicitPool = v, true
	} else if v, ok := p.Config["conn_id"].(string); ok {
		p.pool = v
	}

	if r.connResolver == nil {
		return p, nil
	}
	// The warnings go to the run's own log as well as the server's: the
	// person who has to act on them is the pipeline author, who reads this
	// node's log.
	resolved, warnings, err := r.connResolver.ResolveWithWarningsScoped(p.Config, node.Type, r.credScope(node.ID))
	for _, w := range warnings {
		r.log(node.ID, models.LogLevelWarning, "%s", w)
	}
	if err != nil {
		// #751: a credential that cannot be resolved stops the node here,
		// saying why, instead of letting it run without one.
		r.log(node.ID, models.LogLevelError, "%v", err)
		return p, fmt.Errorf("node %s: %w", node.Name, err)
	}
	p.Config = resolved
	return p, nil
}

type heldPoolKey struct{ pool string }

// withHeldPool marks what runs under ctx as covered by a slot of pool that
// is already taken. A group that names a pool holds its slot while its
// subgraph runs: a node in it that waited for another slot of the same pool
// could wait for ever.
func withHeldPool(ctx context.Context, pool string) context.Context {
	if pool == "" {
		return ctx
	}
	return context.WithValue(ctx, heldPoolKey{pool}, true)
}

func poolHeld(ctx context.Context, pool string) bool {
	return ctx.Value(heldPoolKey{pool}) != nil
}
