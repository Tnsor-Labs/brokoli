package fairqueue

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// drain takes and finishes everything and returns it in one line.
func drain(q *Queue[string]) string {
	var got []string
	for v, ok := q.Take(nil); ok; v, ok = q.Take(nil) {
		got = append(got, v)
		q.Done(v[:1])
	}
	return strings.Join(got, " ")
}

func push(q *Queue[string], values ...string) {
	for _, v := range values {
		q.Push(v[:1], v)
	}
}

func TestTenantsTakeTurns(t *testing.T) {
	q := New[string](0)
	push(q, "a1", "a2", "a3", "a4", "b1", "b2", "c1")
	if q.Len() != 7 {
		t.Errorf("%d wait", q.Len())
	}
	if got := drain(q); got != "a1 b1 c1 a2 b2 a3 a4" || q.Len() != 0 {
		t.Errorf("order %s, and %d wait", got, q.Len())
	}
}

func TestATenantThatWasIdleNeitherOwesNorHasSavedUp(t *testing.T) {
	q := New[string](0)
	push(q, "a1", "a2", "a3", "a4", "a5")
	for range 3 {
		q.Take(nil)
	}
	push(q, "b1", "b2", "b3")
	if got := drain(q); got != "a4 b1 a5 b2 b3" {
		t.Errorf("b came late: %s", got)
	}
	push(q, "b4", "a6") // both have had their turns
	if got := drain(q); got != "b4 a6" {
		t.Errorf("after a pause: %s", got)
	}
}

// Whoever empties its queue and comes back at once must not go first again.
func TestComingBackAtOnceIsNoAdvantage(t *testing.T) {
	q := New[string](0)
	push(q, "a1", "b1", "b2", "b3")
	got := []string{}
	for i := range 6 {
		v, ok := q.Take(nil)
		if !ok {
			break
		}
		got = append(got, v)
		q.Done(v[:1])
		if v[0] == 'a' && i < 5 {
			push(q, fmt.Sprint("a", i+2))
		}
	}
	if s := strings.Join(got, " "); s != "a1 b1 b2 a2 b3 a5" {
		t.Errorf("order %s", s)
	}
}

func TestALimitPassesOverATenant(t *testing.T) {
	q := New[string](2)
	push(q, "a1", "a2", "a3", "a4", "b1")
	take := func() string { v, _ := q.Take(nil); return v }
	if got := []string{take(), take(), take(), take()}; !slices.Equal(got, []string{"a1", "b1", "a2", ""}) {
		t.Errorf("with a at its limit: %q", got)
	}
	push(q, "b2", "b3")
	q.Done("a")
	if got := []string{take(), take(), take()}; !slices.Equal(got, []string{"a3", "b2", ""}) {
		t.Errorf("a has a free place again: %q", got)
	}
}

func TestDoneOnceTooOftenGivesNoPlace(t *testing.T) {
	q := New[string](1)
	push(q, "a1", "a2")
	q.Done("a")
	q.Take(nil)
	if v, ok := q.Take(nil); ok {
		t.Errorf("took %s over the limit", v)
	}
}

func TestWhatDoesNotFitWaits(t *testing.T) {
	q := New[string](0)
	push(q, "a1", "a2x", "b1", "b2x", "a3")
	special := func(v string) bool { return strings.HasSuffix(v, "x") }
	if v, ok := q.Take(special); !ok || v != "a2x" {
		t.Errorf("took %q", v)
	}
	if v, ok := q.Take(func(string) bool { return false }); ok {
		t.Errorf("took %q, which does not fit", v)
	}
	if got := drain(q); got != "a1 b1 b2x a3" {
		t.Errorf("the others: %s", got)
	}
}

// Taking what others left behind does not turn the clock back, which would put
// a new tenant before those who have waited for longer.
func TestTheClockOnlyGoesOn(t *testing.T) {
	q := New[string](0)
	push(q, "a1", "a2x", "a3")
	q.Take(func(v string) bool { return strings.HasSuffix(v, "x") })
	q.Take(nil)
	push(q, "b1")
	if got := drain(q); got != "a3 b1" {
		t.Errorf("order %s", got)
	}
}

func TestTenantsAreForgotten(t *testing.T) {
	q := New[string](3)
	for i := range 1000 {
		name := fmt.Sprint("tenant", i)
		q.Push(name, name)
		q.Push(name, name)
		q.Take(nil)
		q.Take(nil)
		q.Done(name)
		q.Done(name)
	}
	q.Done("tenant0") // once too often
	if len(q.tenants) != 0 {
		t.Errorf("%d tenants are remembered", len(q.tenants))
	}
}

// Whatever comes and goes: a tenant's values keep their order, none is lost, no
// tenant is over its limit, and without one no tenant gets more than two turns
// more than another while all have work waiting.
func TestAnyOrderOfEventsIsFair(t *testing.T) {
	type value struct {
		tenant string
		n      int
	}
	names := []string{"a", "b", "c"}
	for seed := range uint64(500) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		limit := rnd.IntN(4)
		q := New[value](limit)
		pushed, taken, open := map[string]int{}, map[string]int{}, map[string]int{}
		push := func(name string) {
			q.Push(name, value{name, pushed[name]})
			pushed[name]++
		}
		take := func() bool {
			v, ok := q.Take(nil)
			if !ok {
				return false
			}
			if v.n != taken[v.tenant] {
				t.Fatalf("seed %d: %s got its value %d before %d", seed, v.tenant, v.n, taken[v.tenant])
			}
			taken[v.tenant]++
			if open[v.tenant]++; limit > 0 && open[v.tenant] > limit {
				t.Fatalf("seed %d: %s has %d", seed, v.tenant, open[v.tenant])
			}
			return true
		}
		done := func(name string) {
			if open[name] > 0 {
				open[name]--
				q.Done(name)
			}
		}
		for range 200 {
			name := names[rnd.IntN(len(names))]
			switch rnd.IntN(3) {
			case 0:
				push(name)
			case 1:
				take()
			case 2:
				done(name)
			}
		}

		// All have work, and each value is done at once.
		for _, name := range names {
			for open[name] > 0 {
				done(name)
			}
			for range 20 {
				push(name)
			}
		}
		before := maps.Clone(taken)
		for range 30 {
			take()
			turns := []int{}
			for _, name := range names {
				done(name)
				turns = append(turns, taken[name]-before[name])
			}
			// A tenant that was at its limit has tags from then, and catches up.
			if limit == 0 && slices.Max(turns)-slices.Min(turns) > 2 {
				t.Fatalf("seed %d: turns %v", seed, turns)
			}
		}

		for take() {
			for _, name := range names {
				done(name)
			}
		}
		if !maps.Equal(taken, pushed) || q.Len() != 0 || len(q.tenants) != 0 {
			t.Fatalf("seed %d: took %v of %v, %d wait, %d tenants", seed, taken, pushed, q.Len(), len(q.tenants))
		}
	}
}

// BenchmarkQueue takes and adds one with 1000 waiting.
func BenchmarkQueue(b *testing.B) {
	for _, tenants := range []int{1, 10, 1000} {
		b.Run(fmt.Sprint(tenants, " tenants"), func(b *testing.B) {
			q := New[string](0)
			names := make([]string, tenants)
			for i := range names {
				names[i] = fmt.Sprint(i)
			}
			for i := range 1000 {
				q.Push(names[i%tenants], names[i%tenants])
			}
			for b.Loop() {
				name, _ := q.Take(nil)
				q.Done(name)
				q.Push(name, name)
			}
		})
	}
}
