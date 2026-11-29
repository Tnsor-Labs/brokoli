package crypto

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"sync"
)

// DefaultTenant is the tenant a single-key deployment uses. The data_keys
// table is keyed by tenant so one schema serves both a single active key and a
// deployment that partitions keys; core uses only this one.
const DefaultTenant = "default"

// Data-key states.
const (
	DataKeyActive   = "active"   // the key new writes use for this tenant
	DataKeyRetiring = "retiring" // superseded; still needed to read old blobs
	DataKeyRevoked  = "revoked"  // no blob references it; kept for audit
)

// DataKey is one wrapped data-encryption key. The plaintext DEK is never
// stored; WrappedDEK is the DEK sealed by a KeyProvider's KEK.
type DataKey struct {
	ID         uint32 // the key id embedded in every blob this DEK sealed
	Tenant     string
	WrappedDEK []byte
	KEKID      string // which KEK (and version) wrapped it
	State      string
}

// DataKeyStore persists wrapped DEKs. The metadata store implements it; the
// manager depends only on this narrow surface so the crypto package need not
// import the store.
type DataKeyStore interface {
	// ActiveDataKey returns the tenant's active DEK, or ok=false if it has
	// none yet.
	ActiveDataKey(ctx context.Context, tenant string) (dk DataKey, ok bool, err error)
	// DataKeyByID returns the DEK with the given id, regardless of state, so
	// a blob written under a now-retiring key still decrypts.
	DataKeyByID(ctx context.Context, id uint32) (DataKey, error)
	// InsertDataKey stores a new DEK and returns its assigned id. It must
	// enforce one active key per tenant; InsertDataKey of a second active
	// key for a tenant returns an error the manager treats as a lost race.
	InsertDataKey(ctx context.Context, dk DataKey) (id uint32, err error)
}

// DataKeyRewrapper is the extra surface RotateKEK needs: list every data key
// and replace a row's wrapped bytes and kek id. A store implements it so a KEK
// rotation can re-wrap the DEKs under a new provider without touching field
// data. Optional: a store without it cannot rotate the KEK.
type DataKeyRewrapper interface {
	DataKeyStore
	ListDataKeys(ctx context.Context) ([]DataKey, error)
	UpdateDataKeyWrapping(ctx context.Context, id uint32, wrapped []byte, kekID string) error
}

// DEKManager hands out data-encryption keys for field encryption. It unwraps
// DEKs through the KeyProvider and caches the plaintext in memory so the KEK
// is touched only on a cold key, not on the hot path. The cache holds keys
// for the life of the process, the same exposure the master key already has;
// a TTL and zero-on-evict are a later refinement (ADR-051).
type DEKManager struct {
	store DataKeyStore
	kek   KeyProvider // the active provider: wraps every new DEK

	mu        sync.Mutex
	byID      map[uint32][]byte      // key id -> unwrapped DEK
	active    map[string]uint32      // tenant -> active key id
	providers map[string]KeyProvider // provider name -> provider, for unwrap routing
}

// NewDEKManager builds a manager over the given store and active KEK provider.
// The active provider wraps every new DEK; it is also registered for unwrap.
// Add more providers with AddUnwrapProvider to read DEKs wrapped under a
// previous KEK during a rotation.
func NewDEKManager(store DataKeyStore, kek KeyProvider) *DEKManager {
	m := &DEKManager{
		store:     store,
		kek:       kek,
		byID:      map[uint32][]byte{},
		active:    map[string]uint32{},
		providers: map[string]KeyProvider{},
	}
	m.providers[kek.Name()] = kek
	return m
}

// AddUnwrapProvider registers a provider used only to unwrap DEKs whose kekID
// names it, for example the previous KEK while a rotation re-wraps data keys.
// New DEKs are still wrapped under the active provider.
func (m *DEKManager) AddUnwrapProvider(p KeyProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.providers[p.Name()]; !ok {
		m.providers[p.Name()] = p
	}
}

// CurrentDEK returns the tenant's active DEK and its id, for encryption. It
// provisions the tenant's first DEK if it has none.
func (m *DEKManager) CurrentDEK(ctx context.Context, tenant string) ([]byte, uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if id, ok := m.active[tenant]; ok {
		return m.byID[id], id, nil
	}

	dk, ok, err := m.store.ActiveDataKey(ctx, tenant)
	if err != nil {
		return nil, 0, fmt.Errorf("load active data key: %w", err)
	}
	if !ok {
		dk, err = m.provision(ctx, tenant)
		if err != nil {
			return nil, 0, err
		}
	}
	dek, err := m.unwrap(ctx, dk)
	if err != nil {
		return nil, 0, err
	}
	m.byID[dk.ID] = dek
	m.active[tenant] = dk.ID
	return dek, dk.ID, nil
}

// DEKByID returns the DEK a blob was sealed under, for decryption.
func (m *DEKManager) DEKByID(ctx context.Context, id uint32) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if dek, ok := m.byID[id]; ok {
		return dek, nil
	}
	dk, err := m.store.DataKeyByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("load data key %d: %w", id, err)
	}
	dek, err := m.unwrap(ctx, dk)
	if err != nil {
		return nil, err
	}
	m.byID[id] = dek
	return dek, nil
}

// TenantByID returns the tenant a data key belongs to, for deciding whether a
// blob is already sealed under the tenant a re-encrypt sweep wants (ADR-051).
// It does not unwrap the DEK.
func (m *DEKManager) TenantByID(ctx context.Context, id uint32) (string, error) {
	dk, err := m.store.DataKeyByID(ctx, id)
	if err != nil {
		return "", fmt.Errorf("load data key %d: %w", id, err)
	}
	return dk.Tenant, nil
}

// EnsureDefault provisions the default tenant's DEK at startup, so the first
// write does not pay for provisioning and two processes starting together do
// not race on it.
func (m *DEKManager) EnsureDefault(ctx context.Context) error {
	_, _, err := m.CurrentDEK(ctx, DefaultTenant)
	return err
}

// provision generates a fresh DEK, wraps it, and stores it as the tenant's
// active key. On a lost insert race (another process created the active key
// first) it re-reads and returns the winner.
func (m *DEKManager) provision(ctx context.Context, tenant string) (DataKey, error) {
	dek := make([]byte, 32)
	if _, err := io.ReadFull(rand.Reader, dek); err != nil {
		return DataKey{}, fmt.Errorf("generate data key: %w", err)
	}
	wrapped, kekID, err := m.kek.WrapDEK(ctx, dek)
	if err != nil {
		return DataKey{}, fmt.Errorf("wrap data key: %w", err)
	}
	dk := DataKey{Tenant: tenant, WrappedDEK: wrapped, KEKID: kekID, State: DataKeyActive}
	id, err := m.store.InsertDataKey(ctx, dk)
	if err != nil {
		if existing, ok, rerr := m.store.ActiveDataKey(ctx, tenant); rerr == nil && ok {
			return existing, nil
		}
		return DataKey{}, fmt.Errorf("store data key: %w", err)
	}
	dk.ID = id
	return dk, nil
}

func (m *DEKManager) unwrap(ctx context.Context, dk DataKey) ([]byte, error) {
	p, err := m.providerFor(dk.KEKID)
	if err != nil {
		return nil, fmt.Errorf("unwrap data key %d: %w", dk.ID, err)
	}
	dek, err := p.UnwrapDEK(ctx, dk.WrappedDEK, dk.KEKID)
	if err != nil {
		return nil, fmt.Errorf("unwrap data key %d: %w", dk.ID, err)
	}
	if len(dek) != 32 {
		return nil, fmt.Errorf("unwrap data key %d: got %d bytes, want 32", dk.ID, len(dek))
	}
	return dek, nil
}

// providerFor selects the KEK provider that can unwrap a DEK by the scheme of
// its kekID (the part before the first ':', e.g. "software" in "software:v1").
// The caller holds m.mu, or calls before concurrent use.
func (m *DEKManager) providerFor(kekID string) (KeyProvider, error) {
	if p, ok := m.providers[kekScheme(kekID)]; ok {
		return p, nil
	}
	return nil, fmt.Errorf("no KEK provider registered for %q", kekScheme(kekID))
}

// kekScheme is the provider-selecting prefix of a kekID: the part before the
// first ':', or the whole string when there is none.
func kekScheme(kekID string) string {
	if i := strings.IndexByte(kekID, ':'); i >= 0 {
		return kekID[:i]
	}
	return kekID
}

// RotateKEK re-wraps every data key under the active KEK provider, so a
// deployment can move KEK custody (for example to an external key-management
// service) without rewriting any field data -- only the data_keys rows change.
// A data key already wrapped under the active provider is left alone, so the
// rotation is idempotent and safe to re-run. The store must implement
// DataKeyRewrapper. Run it with the server stopped or quiesced.
func (m *DEKManager) RotateKEK(ctx context.Context) (rewrapped, skipped int, err error) {
	rw, ok := m.store.(DataKeyRewrapper)
	if !ok {
		return 0, 0, fmt.Errorf("the store does not support KEK rotation")
	}
	keys, err := rw.ListDataKeys(ctx)
	if err != nil {
		return 0, 0, err
	}
	active := m.kek.Name()
	for _, dk := range keys {
		if kekScheme(dk.KEKID) == active {
			skipped++
			continue
		}
		dek, err := m.unwrap(ctx, dk) // routes to the provider that sealed it
		if err != nil {
			return rewrapped, skipped, fmt.Errorf("rotate data key %d: %w", dk.ID, err)
		}
		wrapped, newKEKID, err := m.kek.WrapDEK(ctx, dek)
		if err != nil {
			return rewrapped, skipped, fmt.Errorf("rotate data key %d: wrap under active KEK: %w", dk.ID, err)
		}
		if err := rw.UpdateDataKeyWrapping(ctx, dk.ID, wrapped, newKEKID); err != nil {
			return rewrapped, skipped, fmt.Errorf("rotate data key %d: update: %w", dk.ID, err)
		}
		// Drop any cached unwrapped copy; the plaintext DEK is unchanged, but
		// this keeps no stale association to the old wrapping.
		m.mu.Lock()
		delete(m.byID, dk.ID)
		m.mu.Unlock()
		rewrapped++
	}
	return rewrapped, skipped, nil
}
