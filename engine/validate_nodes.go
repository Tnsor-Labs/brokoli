package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
)

// NodeQuestions are the nodes of a pipeline whose executor can tell, without
// running them, whether their config would work (extensions.NodeValidator).
// ValidatePipeline does not ask: it runs whenever a pipeline is saved or
// started, and an answer may take the seconds that a plugin needs to start.
type NodeQuestions struct {
	asks  []nodeAsk
	names map[string]string
}

// nodeAsk is what one executor is asked about.
type nodeAsk struct {
	validator extensions.NodeValidator
	nodes     []extensions.NodeConfig
}

// QuestionsAbout finds these nodes in p, the ones in groups included.
func QuestionsAbout(p *models.Pipeline, executors ...extensions.NodeExecutor) *NodeQuestions {
	q := &NodeQuestions{names: map[string]string{}}
	byExecutor := make([]nodeAsk, len(executors))
	q.sort(p.Nodes, executors, byExecutor)
	for _, ask := range byExecutor {
		if ask.validator != nil {
			q.asks = append(q.asks, ask)
		}
	}
	return q
}

// sort gives each node to the executor that would run it, which is the first
// that handles its type.
func (q *NodeQuestions) sort(nodes []models.Node, executors []extensions.NodeExecutor, byExecutor []nodeAsk) {
	for _, n := range nodes {
		q.sort(n.Nodes, executors, byExecutor)
		nodeType := string(n.Type)
		i := slices.IndexFunc(executors, func(e extensions.NodeExecutor) bool { return e != nil && e.CanHandle(nodeType) })
		if i < 0 {
			continue
		}
		if v, ok := executors[i].(extensions.NodeValidator); ok && v.ValidatesNodes(nodeType) {
			byExecutor[i].validator = v
			byExecutor[i].nodes = append(byExecutor[i].nodes, extensions.NodeConfig{ID: n.ID, Name: n.Name, Type: nodeType, Config: n.Config})
			q.names[n.ID] = n.Name
		}
	}
}

// Any reports whether there is something to ask.
func (q *NodeQuestions) Any() bool { return len(q.asks) > 0 }

// Ask returns what is wrong with the nodes. That an executor gave no answer is
// a warning: it says nothing about the pipeline.
func (q *NodeQuestions) Ask(ctx context.Context) (errs, warnings []string) {
	for _, ask := range q.asks {
		problems, err := ask.validator.ValidateNodes(ctx, ask.nodes)
		for _, p := range problems {
			text := p.Message
			if name, ok := q.names[p.NodeID]; ok {
				text = fmt.Sprintf("Node %q (%s): %s", name, p.NodeID, p.Message)
			}
			if p.Warning {
				warnings = append(warnings, text)
			} else {
				errs = append(errs, text)
			}
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("Some nodes could not be validated: %v", err))
		}
	}
	return errs, warnings
}
