package cmd

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/extensions"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
)

// nativeCapabilities is the native-driver capability set this worker
// advertises, read from the shared driver inventory so an install through
// the API is advertised without a restart. An install by another process
// (the drivers CLI) is picked up by a rescan at most every
// nativeRescanInterval.
type nativeCapabilitySource struct {
	mu       sync.Mutex
	lastScan time.Time
}

const nativeRescanInterval = 30 * time.Second

func newNativeCapabilities() *nativeCapabilitySource { return &nativeCapabilitySource{} }

func (n *nativeCapabilitySource) advertised() []string {
	if !engine.NativeADBCWorkerEnabled() {
		return nil
	}
	manager, err := drivers.Shared(drivers.DefaultDir())
	if err != nil {
		log.Printf("Worker: native driver inventory unavailable: %v", err)
		return nil
	}
	n.mu.Lock()
	if time.Since(n.lastScan) > nativeRescanInterval {
		n.lastScan = time.Now()
		if err := manager.LoadAll(); err != nil {
			log.Printf("Worker: rescan native drivers: %v", err)
		}
	}
	n.mu.Unlock()
	return manager.Advertised()
}

// workerCapabilities is what a worker running eng tells the queue it can run,
// given its native drivers.
func workerCapabilities(eng *engine.Engine, native []string) []string {
	caps := slices.Clone(native)
	for _, feature := range models.WorkerFeatures {
		if feature != models.FeatureGenerators || eng.PipelineApplier != nil {
			caps = append(caps, feature)
		}
	}
	for _, exec := range eng.Executors {
		if dispatcher, ok := exec.(extensions.UnitDispatcher); ok {
			caps = append(caps, dispatcher.Capabilities()...)
		}
	}
	return caps
}

// managedDriversTimeout bounds installing the managed set at startup.
const managedDriversTimeout = 10 * time.Minute

// ensureManagedDrivers installs the platform's declared driver set
// (drivers.ManagedEnvVar) from the configured catalog. A build already
// installed costs nothing; one that cannot be installed, or whose library
// is not the declared one, stops the worker, which must not take runs
// pinned to a driver it does not have. A build that cannot load native
// drivers installs none and advertises none, so such runs are not routed
// to it.
func ensureManagedDrivers(ctx context.Context) error {
	if !drivers.Managed() {
		return nil
	}
	set, err := drivers.ManagedDrivers()
	if err != nil {
		return err
	}
	if !engine.NativeADBCWorkerEnabled() {
		log.Printf("Worker: the platform manages %d native driver(s), but this build cannot load native drivers; installing none", len(set))
		return nil
	}
	manager, err := drivers.Shared(drivers.DefaultDir())
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, managedDriversTimeout)
	defer cancel()
	start := time.Now()
	if err := manager.EnsureManaged(ctx, drivers.IndexURL(), set); err != nil {
		return err
	}
	log.Printf("Worker: %d managed native driver(s) ready (%s)", len(set), time.Since(start).Round(time.Millisecond))
	return nil
}
