package fairqueue

import (
	"os"
	"strconv"
	"sync"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// TenantLimit returns how many slots a tenant can have at a time, which is
// BROKOLI_MAX_SLOTS_PER_TENANT, or 0 for any number.
func TenantLimit() int {
	set := os.Getenv("BROKOLI_MAX_SLOTS_PER_TENANT")
	if set == "" {
		return 0
	}
	n, err := strconv.Atoi(set)
	if err != nil || n < 0 {
		common.SLog().Warn("BROKOLI_MAX_SLOTS_PER_TENANT is no number, so tenants have no limit", "value", set)
		return 0
	}
	return n
}

// Slots lets a number of callers work at a time. The others wait in the order of
// a Queue.
type Slots struct {
	mu      sync.Mutex
	size    int
	used    int
	waiting *Queue[chan struct{}]
}

// NewSlots returns size slots, of which one tenant can have perTenant, or all if
// that is 0.
func NewSlots(size, perTenant int) *Slots {
	return &Slots{size: size, waiting: New[chan struct{}](perTenant)}
}

// Acquire waits for a slot. The caller gives it back by calling release, once.
func (s *Slots) Acquire(tenant string) (release func()) {
	turn := make(chan struct{})
	s.mu.Lock()
	s.waiting.Push(tenant, turn)
	s.fill()
	s.mu.Unlock()
	<-turn
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.used--
		s.waiting.Done(tenant)
		s.fill()
	})
}

// Resize changes the number of slots. Those in use above the new number stay
// until they are given back.
func (s *Slots) Resize(size int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.size = size
	s.fill()
}

// InUse returns how many slots callers have.
func (s *Slots) InUse() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Waiting returns how many callers wait.
func (s *Slots) Waiting() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.waiting.Len()
}

// fill gives the free slots to those who are next.
func (s *Slots) fill() {
	for s.used < s.size {
		turn, ok := s.waiting.Take(nil)
		if !ok {
			return
		}
		s.used++
		close(turn)
	}
}
