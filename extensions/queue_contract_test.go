package extensions_test

import (
	"strconv"
	"testing"

	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/extensions/queuetest"
)

func TestTheInMemoryQueueKeepsTheContract(t *testing.T) {
	queuetest.Run(t, func(t *testing.T, tenantLimit int) extensions.JobQueue {
		t.Setenv("BROKOLI_MAX_SLOTS_PER_TENANT", strconv.Itoa(tenantLimit))
		return extensions.DefaultRegistry().JobQueue
	})
}
