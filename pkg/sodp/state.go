package sodp

import (
	"cmp"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultDeltaLogCap = 1000
	defaultMaxKeys     = 100_000 // hard cap on total state keys

	// abandonedAfter is when a run counts as over that never said so. The
	// server that ran it may have died, or the message was lost.
	abandonedAfter = 24 * time.Hour
)

// stateEntry is a versioned value in the state store.
type stateEntry struct {
	Value   any
	Version uint64
	changed time.Time
}

// StateStore is a thread-safe, versioned key-value store with an append-only
// delta log for each key. It is the core data structure of an SODP server.
type StateStore struct {
	mu      sync.RWMutex
	entries map[string]stateEntry
	deltas  map[string]*ringLog // per-key delta ring buffer
	global  atomic.Uint64       // global monotonic version
	logCap  int                 // max delta entries per key
	maxKeys int                 // hard cap on total keys
	full    time.Time           // when the log last said that a key was refused
}

// ringLog keeps the last cap delta entries. O(1) append, O(n) scan for
// DeltasSince (but n is capped at logCap).
//
// It grows to that size: most keys are a run's nodes, which change two or three
// times, and room for a thousand changes to each was most of the memory that a
// server used.
type ringLog struct {
	buf    []DeltaEntry
	oldest int // index of the oldest entry, 0 until the buffer is full
	cap    int
}

func newRingLog(cap int) *ringLog {
	return &ringLog{cap: cap}
}

func (r *ringLog) push(e DeltaEntry) {
	if len(r.buf) < r.cap {
		r.buf = append(r.buf, e)
		return
	}
	r.buf[r.oldest] = e
	r.oldest = (r.oldest + 1) % r.cap
}

// scan calls fn for each entry in chronological order. Stops if fn returns false.
func (r *ringLog) scan(fn func(DeltaEntry) bool) {
	for i := range r.buf {
		if !fn(r.buf[(r.oldest+i)%len(r.buf)]) {
			return
		}
	}
}

// oldestVersion returns the version of the oldest entry, or 0 if empty.
func (r *ringLog) oldestVersion() uint64 {
	if len(r.buf) == 0 {
		return 0
	}
	return r.buf[r.oldest].Version
}

// NewStateStore creates an empty state store.
func NewStateStore() *StateStore {
	return &StateStore{
		entries: make(map[string]stateEntry),
		deltas:  make(map[string]*ringLog),
		logCap:  defaultDeltaLogCap,
		maxKeys: defaultMaxKeys,
	}
}

// Apply atomically mutates a key: computes the diff, increments the version,
// stores the new value, and appends to the delta log. Returns the delta entry
// for fanout. If the diff is empty (no change), returns nil.
func (s *StateStore) Apply(key string, newValue any) *DeltaEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	old, exists := s.entries[key]
	if !exists && !s.makeRoom(key) {
		return nil
	}

	ops := Diff(old.Value, newValue)
	if len(ops) == 0 {
		return nil
	}

	ver := s.global.Add(1)
	s.entries[key] = stateEntry{Value: newValue, Version: ver, changed: time.Now()}

	entry := DeltaEntry{Key: key, Version: ver, Ops: ops}
	s.appendDelta(key, entry)

	return &entry
}

// Append atomically appends an element to a slice-typed state key.
// Emits an O(1) ADD op at JSON Pointer "/-" (RFC 6901 array append) plus,
// when the slice exceeds maxLen, a REMOVE op for the dropped head.
func (s *StateStore) Append(key string, element any, maxLen int) *DeltaEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	old, exists := s.entries[key]
	if !exists && !s.makeRoom(key) {
		return nil
	}
	var slice []any
	if old.Value != nil {
		slice, _ = old.Value.([]any)
	}

	// Copy to avoid mutating the stored slice
	newSlice := make([]any, len(slice)+1)
	copy(newSlice, slice)
	newSlice[len(slice)] = element

	ops := []DeltaOp{{Op: OpAdd, Path: "/-", Value: element}}

	if maxLen > 0 && len(newSlice) > maxLen {
		// Slice grew past the cap — drop the oldest entry (index 0).
		newSlice = newSlice[len(newSlice)-maxLen:]
		ops = append(ops, DeltaOp{Op: OpRemove, Path: "/0"})
	}

	ver := s.global.Add(1)
	s.entries[key] = stateEntry{Value: newSlice, Version: ver, changed: time.Now()}

	entry := DeltaEntry{Key: key, Version: ver, Ops: ops}
	s.appendDelta(key, entry)
	return &entry
}

// Delete removes a key from the store and appends a remove delta.
func (s *StateStore) Delete(key string) *DeltaEntry {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, exists := s.entries[key]; !exists {
		return nil
	}

	ver := s.global.Add(1)
	delete(s.entries, key)

	entry := DeltaEntry{
		Key:     key,
		Version: ver,
		Ops:     []DeltaOp{{Op: OpRemove, Path: "/"}},
	}
	s.appendDelta(key, entry)

	return &entry
}

// Get returns the current value and version for a key.
// Returns nil, 0 if the key does not exist.
func (s *StateStore) Get(key string) (any, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e := s.entries[key]
	return e.Value, e.Version
}

// Snapshot returns all entries matching a key prefix (dot-separated hierarchy).
// An empty prefix returns everything — callers must validate prefix before calling.
func (s *StateStore) Snapshot(prefix string) map[string]stateEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make(map[string]stateEntry)
	for k, v := range s.entries {
		if prefix == "" || k == prefix || hasPrefix(k, prefix) {
			result[k] = v
		}
	}
	return result
}

// eachChild calls fn with the name and value of each key directly under a
// prefix: for "runs" the runs, and not their nodes or logs. fn must not use the
// store, which is locked while it runs.
func (s *StateStore) eachChild(prefix string, fn func(name string, value any)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k, entry := range s.entries {
		if hasPrefix(k, prefix) {
			if name := k[len(prefix)+1:]; !strings.Contains(name, ".") {
				fn(name, entry.Value)
			}
		}
	}
}

// DeltasSince returns all delta entries for a key with version > sinceVersion.
// Returns nil if the history doesn't go back far enough (caller should send full state).
func (s *StateStore) DeltasSince(key string, sinceVersion uint64) []DeltaEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ring := s.deltas[key]
	if ring == nil || len(ring.buf) == 0 {
		return nil
	}

	// Check if our log covers the requested version
	if ring.oldestVersion() > sinceVersion+1 {
		return nil // gap — caller must send full STATE_INIT
	}

	var result []DeltaEntry
	ring.scan(func(d DeltaEntry) bool {
		if d.Version > sinceVersion {
			result = append(result, d)
		}
		return true
	})
	return result
}

// appendDelta adds an entry to the per-key ring buffer (caller must hold write lock).
func (s *StateStore) appendDelta(key string, entry DeltaEntry) {
	ring := s.deltas[key]
	if ring == nil {
		ring = newRingLog(s.logCap)
		s.deltas[key] = ring
	}
	ring.push(entry)
}

// EvictCompleted removes the runs that finished longer than ttl ago, and those
// that have not changed for abandonedAfter. It returns how many keys that were.
func (s *StateStore) EvictCompleted(ttl time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	dead := make(map[string]bool)
	for _, run := range s.runs() {
		finished := !run.finished.IsZero() && run.finished.Before(now.Add(-ttl))
		if finished || run.changed.Before(now.Add(-abandonedAfter)) {
			dead[run.id] = true
		}
	}
	return s.drop(dead)
}

// makeRoom reports whether the store can take a new key. When it is full, the
// runs that finished first go until a tenth of it is free. If that is not
// enough, so do the runs under way that have not changed for the longest time,
// until a hundredth is. The run that the key is of stays (the caller must hold
// the write lock).
func (s *StateStore) makeRoom(key string) bool {
	excess := len(s.entries) + 1 - s.maxKeys
	if excess <= 0 {
		return true
	}
	runs := s.runs()
	slices.SortFunc(runs, func(a, b runUse) int {
		if a.finished.IsZero() != b.finished.IsZero() {
			if a.finished.IsZero() {
				return 1
			}
			return -1
		}
		return cmp.Or(a.finished.Compare(b.finished), a.changed.Compare(b.changed))
	})
	own, _ := runOfKey(key)
	dead := make(map[string]bool)
	underWay, freed := 0, 0
	for _, run := range runs {
		share := 10
		if run.finished.IsZero() {
			share = 100
		}
		if freed >= excess+s.maxKeys/share {
			break
		}
		if run.id == own {
			continue
		}
		dead[run.id] = true
		freed += run.keys
		if run.finished.IsZero() {
			underWay++
		}
	}
	s.drop(dead)
	fits := len(s.entries) < s.maxKeys
	if now := time.Now(); (underWay > 0 || !fits) && now.Sub(s.full) > time.Minute {
		s.full = now
		log.Printf("sodp: the live state is full (%d keys): it no longer follows %d runs that are under way, and has room for new ones: %t", s.maxKeys, underWay, fits)
	}
	return fits
}

// runUse is what the store holds of one run. All its keys go together.
type runUse struct {
	id       string
	keys     int
	changed  time.Time // when the last of them did
	finished time.Time // zero while it is under way
}

// runs returns what the store holds of each run (the caller must hold a lock).
func (s *StateStore) runs() []runUse {
	index := make(map[string]int) // of each run in runs
	var runs []runUse
	for k, entry := range s.entries {
		id, isRun := runOfKey(k)
		if !isRun {
			continue
		}
		i, known := index[id]
		if !known {
			i = len(runs)
			index[id] = i
			runs = append(runs, runUse{id: id})
		}
		run := &runs[i]
		run.keys++
		if entry.changed.After(run.changed) {
			run.changed = entry.changed
		}
		if len(k) == len(runsPrefix)+len(id) {
			run.finished = finishedAt(entry.Value)
		}
	}
	return runs
}

const runsPrefix = "runs."

// runOfKey is the id of the run that a key is of.
func runOfKey(key string) (id string, isRun bool) {
	rest, isRun := strings.CutPrefix(key, runsPrefix)
	if !isRun {
		return "", false
	}
	id, _, _ = strings.Cut(rest, ".")
	return id, true
}

// finishedAt is when the run with this state ended, or zero.
func finishedAt(state any) time.Time {
	run, _ := state.(map[string]any)
	switch run["status"] {
	case "success", "failed", "cancelled":
		text, _ := run["finished_at"].(string)
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			return at
		}
	}
	return time.Time{}
}

// drop removes all keys of the given runs, and the history of keys that are
// gone. It returns the number of keys (the caller must hold the write lock).
func (s *StateStore) drop(runs map[string]bool) int {
	before := len(s.entries)
	if len(runs) > 0 {
		for key := range s.entries {
			if id, isRun := runOfKey(key); isRun && runs[id] {
				delete(s.entries, key)
				delete(s.deltas, key)
			}
		}
	}
	// Every key has a history, so there are more of them only if a key is gone
	// and its history is not, as after Delete.
	if len(s.deltas) > len(s.entries) {
		maps.DeleteFunc(s.deltas, func(key string, _ *ringLog) bool {
			_, exists := s.entries[key]
			return !exists
		})
	}
	return before - len(s.entries)
}

// hasPrefix checks if key starts with prefix followed by a dot separator.
func hasPrefix(key, prefix string) bool {
	if len(key) <= len(prefix) {
		return false
	}
	return key[:len(prefix)] == prefix && key[len(prefix)] == '.'
}
