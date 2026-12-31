package engine

import (
	"os"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/fetchers"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// TestMain relaxes the outbound SSRF policy pkg/fetchers.RESTFetcher
// uses (see ADR-022 / netguard) for this package's own tests: pipeline
// integration tests exercise real source_api nodes against
// httptest.Server -- i.e. loopback -- to simulate an external API, not
// to test the SSRF guard itself. That's covered by pkg/netguard's and
// pkg/fetchers' own dedicated test suites. Production code is
// unaffected: this only changes fetchers.outboundPolicy inside this
// package's test binary.
//
// An engine that a test does not give an artifact folder uses one that is
// removed at the end. The default is in the working folder, which here is the
// source of this package, and the blobs of every run would stay in it. A process
// that a test starts keeps the folder of the one that recovers its runs.
func TestMain(m *testing.M) {
	fetchers.SetOutboundPolicyForTesting(netguard.Policy{AllowLoopback: true})
	const folder = "BROKOLI_ARTIFACT_DIR"
	if os.Getenv(folder) != "" {
		os.Exit(m.Run())
	}
	dir, err := os.MkdirTemp("", "brokoli-engine-test-artifacts-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv(folder, dir)
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
