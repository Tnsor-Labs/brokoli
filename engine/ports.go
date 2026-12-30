package engine

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Tnsor-Labs/brokoli/models"
)

// The ports of a step that declares none, and of an edge that names none
// (ADR-032 section 6).
const (
	defaultOutputPort = "result"
	defaultInputPort  = "input"
)

// edgePorts returns the output and the input port that e connects.
func edgePorts(e models.Edge) (from, to string) {
	from, to = defaultOutputPort, defaultInputPort
	if e.FromPort != "" {
		from = e.FromPort
	}
	if e.ToPort != "" {
		to = e.ToPort
	}
	return from, to
}

func namesPorts(e models.Edge) bool { return e.FromPort != "" || e.ToPort != "" }

// unroutableEdge refuses an edge that names ports. Without it the data of the
// default ports would take the place of what the author asked for.
func unroutableEdge(e models.Edge) string {
	from, to := edgePorts(e)
	return fmt.Sprintf(
		"Edge %s -> %s names ports (%s -> %s), which this server cannot route: it does not advertise the %q execution feature. Remove the port names to use the conventional single result/input connection",
		e.From, e.To, from, to, models.FeatureTaskPortsV1)
}

// portProblems checks the ports of a graph whose edges name them. Edges that
// name none, between steps that have the default ports, are never a problem.
func portProblems(nodes []models.Node, edges []models.Edge) []string {
	byID := make(map[string]models.Node, len(nodes))
	for _, n := range nodes {
		byID[n.ID] = n
	}
	namedInput := make(map[string]bool)
	for _, e := range edges {
		namedInput[e.To] = namedInput[e.To] || e.ToPort != ""
	}

	var problems []string
	feeds := make(map[string]map[string]int) // step -> input port -> edges
	for _, e := range edges {
		from, okFrom := byID[e.From]
		to, okTo := byID[e.To]
		if !okFrom || !okTo {
			continue // reported as an unknown step
		}
		fromPort, toPort := edgePorts(e)
		if namesPorts(e) {
			if problem := portsNotSupported(from, to); problem != "" {
				problems = append(problems, fmt.Sprintf("Edge %s -> %s names ports, but %s", e.From, e.To, problem))
				continue
			}
			if outputs := declaredPorts(from, "outputs"); !hasPort(outputs, fromPort) {
				problems = append(problems, unknownPort(e, from, "output", fromPort, outputs))
			}
		}
		inputs := declaredPorts(to, "inputs")
		if !namesPorts(e) && !namedInput[to.ID] && (len(inputs) == 0 || hasPort(inputs, defaultInputPort)) {
			continue
		}
		if !hasPort(inputs, toPort) {
			problems = append(problems, unknownPort(e, to, "input", toPort, inputs))
			continue
		}
		if feeds[to.ID] == nil {
			feeds[to.ID] = make(map[string]int)
		}
		feeds[to.ID][toPort]++
	}

	for _, n := range nodes {
		if feeds[n.ID] == nil {
			continue
		}
		inputs := declaredPorts(n, "inputs")
		for _, port := range slices.Sorted(maps.Keys(inputs)) {
			switch count := feeds[n.ID][port]; {
			case count > 1 && n.Type == models.NodeTypeTask:
				problems = append(problems, fmt.Sprintf("Node %q: input port %q takes one edge, and %d lead to it. A union step before it makes one of them", n.Name, port, count))
			case count == 0 && inputs[port] == "one":
				problems = append(problems, fmt.Sprintf("Node %q: no edge leads to input port %q, which is required", n.Name, port))
			}
		}
	}
	return problems
}

// portsNotSupported says why an edge between two steps cannot name ports.
func portsNotSupported(from, to models.Node) string {
	if from.Type == models.NodeTypeCondition {
		return fmt.Sprintf("%q is a condition, whose edges only choose a branch", from.Name)
	}
	for _, n := range []models.Node{from, to} {
		if _, mapped := n.Config["map"]; mapped || nodeHasExpansion(n) {
			return fmt.Sprintf("%q is mapped, and a mapped step has only its one input and one result", n.Name)
		}
	}
	return ""
}

// declaredPorts returns the cardinality of each port of a step, by name.
// Only a task declares ports of its own. How many inputs another step takes
// is checked with its type, so here its input takes many.
func declaredPorts(n models.Node, group string) map[string]string {
	if n.Type != models.NodeTypeTask || n.Interface == nil {
		if group == "outputs" {
			return map[string]string{defaultOutputPort: "one"}
		}
		return map[string]string{defaultInputPort: "many"}
	}
	declared, _ := n.Interface[group].(map[string]any)
	ports := make(map[string]string, len(declared))
	for name, raw := range declared {
		ports[name] = "one"
		port, _ := raw.(map[string]any)
		if cardinality, ok := port["cardinality"].(string); ok {
			ports[name] = cardinality
		}
	}
	return ports
}

func hasPort(ports map[string]string, name string) bool {
	_, ok := ports[name]
	return ok
}

func unknownPort(e models.Edge, n models.Node, direction, port string, ports map[string]string) string {
	has := "none"
	if len(ports) > 0 {
		has = strings.Join(slices.Sorted(maps.Keys(ports)), ", ")
	}
	return fmt.Sprintf("Edge %s -> %s: %q has no %s port %q (it has %s)", e.From, e.To, n.Name, direction, port, has)
}
