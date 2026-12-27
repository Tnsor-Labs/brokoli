package fairqueue

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestSlotsAreGivenInTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSlots(1, 0)
		release := s.Acquire("a")
		order := make(chan string, 4)
		for _, name := range []string{"a", "a", "a", "b"} {
			go func() {
				release := s.Acquire(name)
				order <- name
				release()
			}()
			synctest.Wait()
		}
		if s.InUse() != 1 || s.Waiting() != 4 {
			t.Errorf("%d in use and %d waiting", s.InUse(), s.Waiting())
		}
		release()
		release() // once too often
		if got := <-order + <-order + <-order + <-order; got != "abaa" {
			t.Errorf("order %s", got)
		}
		synctest.Wait()
		if s.InUse() != 0 || s.Waiting() != 0 {
			t.Errorf("%d in use and %d waiting", s.InUse(), s.Waiting())
		}
	})
}

func TestATenantLeavesSlotsFreeAtItsLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSlots(3, 2)
		first := s.Acquire("a")
		s.Acquire("a")
		got := false
		go func() { s.Acquire("a"); got = true }()
		synctest.Wait()
		if got {
			t.Error("a has three")
		}
		s.Acquire("b") // does not wait
		first()
		synctest.Wait()
		if !got {
			t.Error("a waits though it has one")
		}
	})
}

// Slots in use when the number changes are given back like any other.
func TestResize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewSlots(1, 0)
		first := s.Acquire("a")
		var got atomic.Int32
		for range 3 {
			go func() { s.Acquire("a"); got.Add(1) }()
		}
		synctest.Wait()
		s.Resize(3)
		synctest.Wait()
		if got.Load() != 2 {
			t.Errorf("%d more with three slots, want 2", got.Load())
		}
		s.Resize(2)
		first()
		synctest.Wait()
		if got.Load() != 2 || s.InUse() != 2 {
			t.Errorf("%d more, %d in use, with two slots", got.Load(), s.InUse())
		}
		s.Resize(3)
		synctest.Wait()
		if got.Load() != 3 {
			t.Errorf("%d more in the end", got.Load())
		}
	})
}

func TestTenantLimit(t *testing.T) {
	for set, want := range map[string]int{"": 0, "6": 6, "0": 0, "-1": 0, "six": 0} {
		t.Setenv("BROKOLI_MAX_SLOTS_PER_TENANT", set)
		if got := TenantLimit(); got != want {
			t.Errorf("%q is a limit of %d, want %d", set, got, want)
		}
	}
}

func TestSlotsUnderLoad(t *testing.T) {
	s := NewSlots(4, 3)
	var now, most atomic.Int32
	var wg sync.WaitGroup
	for i := range 400 {
		wg.Go(func() {
			release := s.Acquire(string(rune('a' + i%5)))
			defer release()
			n := now.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			now.Add(-1)
		})
	}
	wg.Wait()
	if most.Load() > 4 || s.InUse() != 0 || s.Waiting() != 0 {
		t.Errorf("at most %d at a time, %d in use, %d waiting", most.Load(), s.InUse(), s.Waiting())
	}
}
