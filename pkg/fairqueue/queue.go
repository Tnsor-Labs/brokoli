// Package fairqueue decides which of the waiting work goes next, so that no
// tenant makes the others wait for all of its own (ADR-052).
package fairqueue

// Queue holds the values that wait. The tenants that have some take turns, and
// those of one tenant keep their order.
//
// It is start-time fair queuing. A value gets a tag when it comes, one above
// the last tag of its tenant and above that of the value taken last, and the
// lowest tag goes first. So a burst of any size puts one value before the next
// of another tenant, a tenant that was idle has saved up no turns, and nothing
// waits for ever.
//
// A Queue is not safe for use by several goroutines: whoever has one also has a
// lock around what belongs to it.
type Queue[T any] struct {
	limit   int // of values taken and not done, per tenant; 0 for none
	tenants map[string]*tenant[T]
	clock   uint64 // the tag of the value taken last
	arrived uint64
	waiting int
}

// tenant is kept while it has values that wait or that are not done.
type tenant[T any] struct {
	waiting []entry[T]
	last    uint64 // tag given
	taken   int    // and not done
}

type entry[T any] struct {
	value   T
	tag     uint64
	arrival uint64 // decides between equal tags
}

func (e entry[T]) before(o entry[T]) bool {
	return e.tag < o.tag || e.tag == o.tag && e.arrival < o.arrival
}

// New returns a queue that lets a tenant have at most limit values taken and
// not done at a time, or any number if limit is 0.
func New[T any](limit int) *Queue[T] {
	return &Queue[T]{limit: limit, tenants: map[string]*tenant[T]{}}
}

// Len returns how many values wait.
func (q *Queue[T]) Len() int { return q.waiting }

// Push adds a value of a tenant.
func (q *Queue[T]) Push(name string, value T) {
	t := q.tenants[name]
	if t == nil {
		t = &tenant[T]{}
		q.tenants[name] = t
	}
	t.last = max(t.last, q.clock) + 1
	q.arrived++
	q.waiting++
	t.waiting = append(t.waiting, entry[T]{value: value, tag: t.last, arrival: q.arrived})
}

// Take removes and returns the value that goes next, of those that fit accepts;
// a nil fit accepts all. It passes over a tenant that is at its limit, whose
// values keep their tags. Done has to follow when the value is no longer worked
// on.
func (q *Queue[T]) Take(fit func(T) bool) (value T, ok bool) {
	var from *tenant[T]
	var next entry[T]
	at := 0
	for _, t := range q.tenants {
		if q.limit > 0 && t.taken >= q.limit {
			continue
		}
		for i, e := range t.waiting {
			if from != nil && !e.before(next) {
				break // nor is any after it
			}
			if fit == nil || fit(e.value) {
				from, next, at = t, e, i
				break
			}
		}
	}
	if from == nil {
		return value, false
	}
	from.waiting = remove(from.waiting, at)
	from.taken++
	q.waiting--
	// A value that only some take may have an old tag.
	q.clock = max(q.clock, next.tag)
	return next.value, true
}

// Done says that a value of a tenant, which Take returned, is not worked on any
// more. To have it wait again, Push it.
func (q *Queue[T]) Done(name string) {
	t := q.tenants[name]
	if t == nil || t.taken == 0 {
		return
	}
	t.taken--
	if t.taken == 0 && len(t.waiting) == 0 {
		// The clock has reached all of its tags, so a new one gets the same.
		delete(q.tenants, name)
	}
}

// remove takes out the value at i. The first is cut off, which does not move the
// others, and its place is cleared so that nothing holds on to it.
func remove[T any](s []entry[T], i int) []entry[T] {
	if i == 0 {
		s[0] = entry[T]{}
		return s[1:]
	}
	return append(s[:i], s[i+1:]...)
}
