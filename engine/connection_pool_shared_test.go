package engine

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Tnsor-Labs/brokoli/store"
	"github.com/Tnsor-Labs/brokoli/store/storetest"
)

// Two servers, each with its own count, share one database and one budget.
func TestConnectionPoolCoversEveryServer(t *testing.T) {
	st, err := storetest.NewSQLiteStore(filepath.Join(t.TempDir(), "p.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	servers := []*connectionPools{newConnectionPools(st), newConnectionPools(st)}

	var inUse, peak, waits atomic.Int32
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			release, err := servers[i%2].Take(t.Context(), "wh", 2, func(int, int) { waits.Add(1) })
			if err != nil {
				t.Error(err)
				return
			}
			n := inUse.Add(1)
			for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
			}
			time.Sleep(20 * time.Millisecond)
			inUse.Add(-1)
			release()
		})
	}
	wg.Wait()
	if got := peak.Load(); got != 2 {
		t.Errorf("%d nodes used a 2-slot connection at once", got)
	}
	if got := waits.Load(); got == 0 || got > 12 {
		t.Errorf("%d waits were reported for 12 nodes", got)
	}
	if claimed, held, err := st.ClaimConnectionSlot("wh", "after", 1, time.Minute); err != nil || !claimed {
		t.Errorf("a slot stayed taken after every node finished: %d held, %v", held, err)
	}
}

func TestAWaitForAnotherServersSlotCanBeCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := &fakeSlots{full: true}
		p := newConnectionPools(nil)
		p.shared = slots
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var waits int
		if _, err := p.Take(ctx, "wh", 1, func(int, int) { waits++ }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a cancelled wait returned %v", err)
		}
		if waits != 1 {
			t.Errorf("the wait was reported %d times, want once", waits)
		}
		if n := slots.claims.Load(); n < 20 || n > 60 {
			t.Errorf("a minute of waiting asked the store %d times", n)
		}
		if p.inUse["wh"] != 0 {
			t.Error("the cancelled node still holds this process's slot")
		}
	})
}

func TestAHeldSlotIsRenewedUntilReleased(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := &fakeSlots{}
		p := newConnectionPools(nil)
		p.shared = slots
		release, err := p.Take(t.Context(), "wh", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2*store.DefaultLeaseDuration + time.Second)
		if slots.renewals.Load() != 6 {
			t.Errorf("renewed %d times over two leases, want 6", slots.renewals.Load())
		}
		release()
		time.Sleep(store.DefaultLeaseDuration)
		if slots.renewals.Load() != 6 {
			t.Error("a released slot was renewed")
		}
		if slots.releases.Load() != 1 || p.inUse["wh"] != 0 {
			t.Errorf("released %d times, %d still in use here", slots.releases.Load(), p.inUse["wh"])
		}
	})
}

func TestASlotClaimOutlastsAShortStoreFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slots := &fakeSlots{failUntil: time.Now().Add(slotStoreGrace / 2)}
		p := newConnectionPools(nil)
		p.shared = slots
		release, err := p.Take(t.Context(), "wh", 1, nil)
		if err != nil {
			t.Fatalf("a store that came back within the grace failed the node: %v", err)
		}
		release()

		slots.failUntil = time.Now().Add(time.Hour)
		if _, err := p.Take(t.Context(), "wh", 1, nil); !errors.Is(err, errSlotStore) {
			t.Fatalf("a store that stayed down returned %v", err)
		}
		if p.inUse["wh"] != 0 {
			t.Error("the failed node still holds this process's slot")
		}
	})
}

// Answers in between mean the store works: only a failure without a break
// counts against the grace.
func TestAnUnreliableStoreDoesNotFailAWaitingNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newConnectionPools(nil)
		p.shared = &fakeSlots{full: true, failEvery: 3}
		ctx, cancel := context.WithTimeout(t.Context(), 10*slotStoreGrace)
		defer cancel()
		if _, err := p.Take(ctx, "wh", 1, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("a node waiting on a store that answers now and then got %v", err)
		}
	})
}

var errSlotStore = errors.New("store is down")

type fakeSlots struct {
	full      bool
	failUntil time.Time
	// failEvery fails every claim but one in failEvery.
	failEvery                  int32
	claims, renewals, releases atomic.Int32
}

func (f *fakeSlots) ClaimConnectionSlot(_, _ string, limit int, _ time.Duration) (bool, int, error) {
	n := f.claims.Add(1)
	if time.Now().Before(f.failUntil) || f.failEvery > 0 && n%f.failEvery != 0 {
		return false, 0, errSlotStore
	}
	return !f.full, limit, nil
}

func (f *fakeSlots) RenewConnectionSlot(string, string, time.Duration) error {
	f.renewals.Add(1)
	return nil
}

func (f *fakeSlots) ReleaseConnectionSlot(string, string) error {
	f.releases.Add(1)
	return nil
}
