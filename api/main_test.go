package api

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// TestMain keeps every test in this package away from the developer's real
// native driver directory and catalog. Driver routes act on
// drivers.DefaultDir(), and a test that drives DELETE /api/drivers/{name}
// through the router as an admin once removed a real installed driver
// build from ~/.brokoli/drivers. A test that wants a driver directory sets
// its own with t.Setenv, which overrides this one.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "brokoli-api-test-")
	if err != nil {
		panic(err)
	}
	_ = os.Setenv("BROKOLI_DRIVER_DIR", filepath.Join(dir, "drivers"))
	// The default is in the working folder, the source of this package.
	_ = os.Setenv("BROKOLI_ARTIFACT_DIR", filepath.Join(dir, "artifacts"))
	_ = os.Setenv("BROKOLI_DRIVER_INDEX", "")
	// Hash passwords at bcrypt's minimum cost in tests. Production defaults to
	// cost 12 (bcryptCost), but this package creates and re-hashes many users,
	// and cost 12 is ~4x slower per hash than the old cost-10 default, which
	// pushed the suite past its 18-minute CI timeout. A test that specifically
	// exercises the cost (TestBcryptCost) overrides this with t.Setenv.
	_ = os.Setenv("BROKOLI_BCRYPT_COST", strconv.Itoa(bcrypt.MinCost))
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
