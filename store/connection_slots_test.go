package store

import (
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/common"
)

// Each test runs against two stores on one database, as two servers would.
func eachSlotStore(t *testing.T, test func(t *testing.T, a, b ConnectionSlotStore)) {
	t.Run("sqlite", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "slots.db")
		open := func() ConnectionSlotStore {
			s, err := NewSQLiteStore(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
		test(t, open(), open())
	})
	t.Run("postgres", func(t *testing.T) {
		url := os.Getenv("BROKOLI_TEST_POSTGRES_URL")
		if url == "" {
			t.Skip("BROKOLI_TEST_POSTGRES_URL not set")
		}
		open := func() ConnectionSlotStore {
			s, err := NewPostgresStore(url)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
		test(t, open(), open())
	})
}

func claimSlot(t *testing.T, s ConnectionSlotStore, pool, holder string, limit int, lease time.Duration, want bool, wantInUse int) {
	t.Helper()
	claimed, inUse, err := s.ClaimConnectionSlot(pool, holder, limit, lease)
	if err != nil {
		t.Fatal(err)
	}
	if claimed != want || inUse != wantInUse {
		t.Fatalf("%s claims %s: %v with %d in use, want %v with %d", holder, pool, claimed, inUse, want, wantInUse)
	}
}

func TestConnectionSlotsAreCountedAcrossServers(t *testing.T) {
	eachSlotStore(t, func(t *testing.T, a, b ConnectionSlotStore) {
		pool, other := common.NewID(), common.NewID()
		claimSlot(t, a, pool, "one", 2, time.Minute, true, 1)
		claimSlot(t, b, pool, "two", 2, time.Minute, true, 2)
		claimSlot(t, b, pool, "three", 2, time.Minute, false, 2)
		claimSlot(t, b, other, "three", 1, time.Minute, true, 1)
		claimSlot(t, a, pool, "three", 3, time.Minute, true, 3)

		if err := b.ReleaseConnectionSlot(pool, "one"); err != nil {
			t.Fatal(err)
		}
		if err := b.ReleaseConnectionSlot(pool, "one"); err != nil {
			t.Fatalf("releasing a slot that is gone: %v", err)
		}
		claimSlot(t, a, pool, "four", 3, time.Minute, true, 3)
	})
}

func TestConnectionSlotLeases(t *testing.T) {
	eachSlotStore(t, func(t *testing.T, a, b ConnectionSlotStore) {
		pool := common.NewID()
		claimSlot(t, a, pool, "dead", 1, 300*time.Millisecond, true, 1)
		claimSlot(t, b, pool, "next", 1, time.Minute, false, 1)
		time.Sleep(400 * time.Millisecond)
		claimSlot(t, b, pool, "next", 1, 300*time.Millisecond, true, 1)

		// Renewed, it outlives its first lease.
		if err := b.RenewConnectionSlot(pool, "next", time.Minute); err != nil {
			t.Fatal(err)
		}
		time.Sleep(400 * time.Millisecond)
		claimSlot(t, a, pool, "last", 1, time.Minute, false, 1)

		// One that lost its slot while still working counts again.
		if err := a.RenewConnectionSlot(pool, "dead", time.Minute); err != nil {
			t.Fatal(err)
		}
		claimSlot(t, a, pool, "last", 2, time.Minute, false, 2)
	})
}

func TestConnectionSlotClaimsDoNotRace(t *testing.T) {
	eachSlotStore(t, func(t *testing.T, a, b ConnectionSlotStore) {
		for round := 0; round < 5; round++ {
			pool := common.NewID()
			var claimed atomic.Int32
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 16 {
				s := a
				if i%2 == 1 {
					s = b
				}
				wg.Go(func() {
					<-start
					ok, _, err := s.ClaimConnectionSlot(pool, common.NewID(), 3, time.Minute)
					if err != nil {
						t.Error(err)
					}
					if ok {
						claimed.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()
			if got := claimed.Load(); got != 3 {
				t.Fatalf("%d of 16 claims got one of 3 slots", got)
			}
		}
	})
}
