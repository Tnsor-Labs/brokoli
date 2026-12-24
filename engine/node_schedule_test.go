package engine

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// schedulePipeline has a node for each letter of nodes, in that order, and
// an edge for each pair. A capital letter is a condition node; "A>b" is the
// edge it takes when true, and "A!b" the one when false.
func schedulePipeline(nodes string, edges ...string) *models.Pipeline {
	p := &models.Pipeline{IRVersion: models.ConditionalEdgesIRVersion}
	for _, id := range strings.Split(nodes, "") {
		n := models.Node{ID: id, Name: id, Type: models.NodeTypeTransform}
		switch {
		case id >= "A" && id <= "Z":
			n.Type = models.NodeTypeCondition
		case id == "j":
			n.Type = models.NodeTypeJoin
		}
		p.Nodes = append(p.Nodes, n)
	}
	for _, e := range edges {
		edge := models.Edge{From: e[:1], To: e[len(e)-1:]}
		if len(e) == 3 {
			branch := e[1] == '>'
			edge.Condition = &branch
		}
		p.Edges = append(p.Edges, edge)
	}
	return p
}

// playSchedule finishes the nodes in the given order and returns what each
// step made ready ("+b") or skipped ("-c"). A condition is always true.
func playSchedule(t *testing.T, p *models.Pipeline, order string) (string, *nodeSchedule, error) {
	t.Helper()
	s, err := newNodeSchedule(p)
	if err != nil {
		return "", nil, err
	}
	var steps []string
	collect := func() error {
		var step strings.Builder
		for {
			ready, skipped, err := s.next()
			if err != nil {
				return err
			}
			for _, n := range ready {
				step.WriteString("+" + n.ID)
			}
			for _, n := range skipped {
				step.WriteString("-" + n.ID)
				s.skip(n)
			}
			if len(skipped) == 0 {
				steps = append(steps, step.String())
				return nil
			}
		}
	}
	if err := collect(); err != nil {
		return "", s, err
	}
	yes := true
	for _, id := range strings.Split(order, "") {
		if id == "" {
			break
		}
		if err := s.finish(p.Nodes[s.index[id]], &yes); err != nil {
			return strings.Join(steps, " "), s, err
		}
		if err := collect(); err != nil {
			return strings.Join(steps, " "), s, err
		}
	}
	return strings.Join(steps, " "), s, nil
}

func TestNodeScheduleStartsANodeWhenItsInputsHaveEnded(t *testing.T) {
	for _, c := range []struct {
		name  string
		pipe  *models.Pipeline
		order string
		want  string
		left  int
		err   string
	}{
		{name: "a chain beside a slow node", pipe: schedulePipeline("sabcx", "sa", "sx", "ab", "bc"), order: "sabcx", want: "+s +a+x +b +c  "},
		{name: "a node with two inputs waits for both", pipe: schedulePipeline("sabu", "sa", "sb", "au", "bu"), order: "sbau", want: "+s +a+b  +u "},
		{name: "in the order of the pipeline, not of the edges", pipe: schedulePipeline("scba", "sa", "sb", "sc"), order: "scba", want: "+s +c+b+a   "},
		{name: "a branch that is not taken is skipped to its end", pipe: schedulePipeline("Abcd", "A>b", "A!c", "cd"), order: "Ab", want: "+A +b-c-d "},
		{name: "one active input is enough", pipe: schedulePipeline("Abcu", "A>b", "A!c", "bu", "cu"), order: "Abu", want: "+A +b-c +u "},
		{name: "a join needs all of them", pipe: schedulePipeline("Abcj", "A>b", "A!c", "bj", "cj"), order: "Ab", want: "+A +b-c", left: 1, err: "join node j (j) has an inactive required input: 1 of 2"},
		{name: "a circle never starts", pipe: schedulePipeline("sab", "sa", "ab", "ba"), order: "s", want: "+s ", left: 2},
		{name: "an edge to a node that is gone", pipe: schedulePipeline("ab", "ab", "az"), order: "ab", want: "+a +b "},
		{name: "an edge from a node that is gone", pipe: schedulePipeline("ab", "ab", "zb"), order: "ab", err: "node b waits for z, which is not in the pipeline"},
		{name: "one id twice", pipe: schedulePipeline("aa"), err: `two nodes have the id "a"`},
		{name: "a condition on the edge of another node", pipe: schedulePipeline("ab", "a>b"), order: "a", want: "+a", left: 1, err: "originates from non-condition node"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, s, err := playSchedule(t, c.pipe, c.order)
			if c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) || c.err == "" && err != nil {
				t.Fatalf("error %v, want %q", err, c.err)
			}
			if got != c.want {
				t.Errorf("steps %q, want %q", got, c.want)
			}
			if s != nil && s.left != c.left {
				t.Errorf("%d nodes left, want %d", s.left, c.left)
			}
		})
	}
}

// Before IR 2.1 an edge has no condition to go by, whatever it carries.
func TestNodeScheduleRoutesOnlyWhereThePipelineCan(t *testing.T) {
	p := schedulePipeline("Abc", "A>b", "A!c")
	p.IRVersion = "2.0"
	if got, _, err := playSchedule(t, p, "Abc"); err != nil || got != "+A +b+c  " {
		t.Errorf("steps %q, %v: want both branches", got, err)
	}
}

func TestNodeScheduleNamesTheNodesOfACircle(t *testing.T) {
	_, s, err := playSchedule(t, schedulePipeline("sab", "sa", "ab", "ba"), "s")
	if err != nil {
		t.Fatal(err)
	}
	if got := s.stalled().Error(); got != "scheduler stalled with unresolved nodes: a(unresolved=1,active=1), b(unresolved=1,active=0)" {
		t.Error(got)
	}
}

// stepExecutor runs a function for each node of type "step".
type stepExecutor func(nodeID string) error

func (x stepExecutor) Name() string                   { return "test-step" }
func (x stepExecutor) CanHandle(nodeType string) bool { return nodeType == "step" }
func (x stepExecutor) Execute(ctx extensions.ExecutionContext) (*extensions.ExecutionResult, error) {
	if err := x(ctx.NodeID); err != nil {
		return nil, err
	}
	return &extensions.ExecutionResult{OutputData: &common.DataSet{Columns: []string{"ok"}, Rows: []common.DataRow{{"ok": true}}}}, nil
}

// runSteps runs a pipeline of a source "s" and steps, and returns the run.
func runSteps(t *testing.T, step stepExecutor, steps string, edges ...string) *models.Run {
	t.Helper()
	eng, s := newExecCtxTestEngine(t)
	eng.Executors = []extensions.NodeExecutor{step}
	p := schedulePipeline("s"+steps, edges...)
	p.ID, p.Name, p.Enabled, p.IRVersion = common.NewID(), "steps", true, ""
	for i := range p.Nodes {
		p.Nodes[i].Type = "step"
	}
	p.Nodes[0].Type, p.Nodes[0].Config = models.NodeTypeSourceFile, map[string]any{"path": execCtxSourceCSV(t), "format": "csv"}
	if err := s.CreatePipeline(p); err != nil {
		t.Fatal(err)
	}
	run, err := eng.RunPipeline(p.ID)
	if run == nil {
		t.Fatal(err)
	}
	return run
}

// One branch goes on while another is still at work. Every node used to
// wait until all that started with the one before it had ended: here x
// waits for c, so the run would never end.
func TestABranchDoesNotWaitForAnother(t *testing.T) {
	cDone := make(chan struct{})
	run := runSteps(t, func(id string) error {
		switch id {
		case "c":
			close(cDone)
		case "x":
			select {
			case <-cDone:
			case <-time.After(20 * time.Second):
				return errors.New("c did not run while x was running")
			}
		}
		return nil
	}, "abcx", "sa", "sx", "ab", "bc")
	if run.Status != models.RunStatusSuccess {
		t.Errorf("run %s: %s", run.Status, run.Error)
	}
}

// After a failure nothing new starts, and the run ends only when the nodes
// at work have ended.
func TestAFailureStartsNothingNewAndWaitsForWhatRuns(t *testing.T) {
	var mu sync.Mutex
	var ran []string
	failed := make(chan struct{})
	run := runSteps(t, func(id string) error {
		if id == "a" {
			defer close(failed)
			return errors.New("a broke")
		}
		if id == "x" {
			<-failed
			time.Sleep(200 * time.Millisecond)
		}
		mu.Lock()
		defer mu.Unlock()
		ran = append(ran, id)
		return nil
	}, "abxy", "sa", "sx", "ab", "xy")
	mu.Lock()
	defer mu.Unlock()
	if run.Status != models.RunStatusFailed || !strings.Contains(run.Error, "a broke") {
		t.Errorf("run %s: %s", run.Status, run.Error)
	}
	if fmt.Sprint(ran) != "[x]" {
		t.Errorf("ran %v, want x and nothing after it", ran)
	}
}

func TestNoMoreNodesRunAtOnceThanAllowed(t *testing.T) {
	t.Setenv("BROKOLI_MAX_PARALLEL_NODES", "2")
	var mu sync.Mutex
	now, most, all := 0, 0, 0
	two := make(chan struct{})
	run := runSteps(t, func(string) error {
		mu.Lock()
		now++
		all++
		if most = max(most, now); all == 2 {
			close(two)
		}
		mu.Unlock()
		// The first waits for the second, so two are at work at once.
		select {
		case <-two:
		case <-time.After(20 * time.Second):
		}
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		now--
		mu.Unlock()
		return nil
	}, "abcdefg", "sa", "sb", "sc", "sd", "se", "sf", "sg")
	if run.Status != models.RunStatusSuccess || all != 7 || most != 2 {
		t.Errorf("run %s (%s): %d nodes ran, %d at once, want 7 and 2", run.Status, run.Error, all, most)
	}
}
