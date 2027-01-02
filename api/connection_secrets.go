package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/drivers"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/secretstore"
	"github.com/Tnsor-Labs/brokoli/pkg/sftpclient"
	"github.com/Tnsor-Labs/brokoli/store"
)

// secretRefErrors checks a connection's secret:// references against its
// workspace when it is saved: the store exists there, and a #field suits
// the provider's shape. Nothing is fetched (ADR-041 section 8). It covers
// password_ref, extra_ref, and any string inside the submitted extra
// document.
func (h *ConnectionHandler) secretRefErrors(r *http.Request, c *models.Connection) string {
	var refs []struct{ field, ref string }
	add := func(field, ref string) {
		if secretstore.IsRef(ref) {
			refs = append(refs, struct{ field, ref string }{field, ref})
		}
	}
	add("password_ref", c.PasswordRef)
	add("extra_ref", c.ExtraRef)
	if strings.Contains(c.Extra, secretstore.Scheme+"://") {
		var doc map[string]any
		if json.Unmarshal([]byte(c.Extra), &doc) == nil {
			var walk func(m map[string]any, prefix string)
			walk = func(m map[string]any, prefix string) {
				for k, v := range m {
					switch t := v.(type) {
					case string:
						add("extra."+prefix+k, t)
					case map[string]any:
						walk(t, prefix+k+".")
					}
				}
			}
			walk(doc, "")
		}
	}
	if len(refs) == 0 {
		return ""
	}
	if _, ok := h.store.(store.SecretStoreStore); !ok || h.secretStores == nil {
		return refs[0].field + ": secret:// references need secret stores, which this server does not have"
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].field < refs[j].field })
	for _, f := range refs {
		ref, err := secretstore.ParseRef(f.ref)
		if err != nil {
			return f.field + ": " + err.Error()
		}
		st, err := scopedStore(h.store, r).SecretStoreFor(c.WorkspaceID, ref.Store)
		if err != nil {
			return fmt.Sprintf("%s: %s: no secret store named %q in this workspace", f.field, f.ref, ref.Store)
		}
		p, ok := h.secretStores.Providers().Get(st.Provider)
		if !ok {
			return fmt.Sprintf("%s: secret store %q uses provider %q, which this server does not have", f.field, st.Name, st.Provider)
		}
		if err := secretstore.CheckShape(ref, p.Shape()); err != nil {
			return f.field + ": " + err.Error()
		}
	}
	return ""
}

// hostKeyError refuses host key settings no run would use.
func hostKeyError(c *models.Connection) string {
	c.HostKey = strings.TrimSpace(c.HostKey)
	if c.Type != models.ConnTypeSFTP && (c.HostKey != "" || c.SkipHostKeyCheck) {
		return "host_key and insecure_skip_host_key_check apply to sftp connections only"
	}
	if c.HostKey != "" && c.SkipHostKeyCheck {
		return "set host_key or insecure_skip_host_key_check, not both: with the check skipped the key is never compared"
	}
	if err := sftpclient.ValidateHostKey(c.HostKey); err != nil {
		return err.Error()
	}
	return ""
}

// driverIdentityError checks a connection's pinned native driver build, if
// any, and normalizes it. It checks the identity's shape and where it may be
// used, not that the build is installed here: the server saving a
// connection is not necessarily a worker that will run it, and the worker
// that does reports a missing build.
func driverIdentityError(c *models.Connection) string {
	if c.DriverIdentity == nil {
		if c.Type == models.ConnTypeFlightSQL {
			return "a Flight SQL connection is read through a native driver and must name the installed build it uses (driver_identity)"
		}
		return ""
	}
	if !drivers.ValidIdentity(*c.DriverIdentity) {
		return "driver_identity must name a driver build: its name, version and library_sha256 (the SHA-256 of the installed library)"
	}
	if !engine.IsNativeADBCConnection(c) {
		kinds := drivers.NativeConnectionTypes()
		names := make([]string, len(kinds))
		for i, k := range kinds {
			names[i] = string(k)
		}
		return fmt.Sprintf("driver_identity applies to %s connections, not %s", strings.Join(names, ", "), c.Type)
	}
	if !drivers.Serves(c.DriverIdentity.Name, c.Type) {
		usable := drivers.UsableBy(c.DriverIdentity.Name)
		if len(usable) == 0 {
			return fmt.Sprintf("driver %q cannot be used by any connection yet", c.DriverIdentity.Name)
		}
		names := make([]string, len(usable))
		for i, k := range usable {
			names[i] = string(k)
		}
		return fmt.Sprintf("driver %q does not serve %s connections; it serves %s", c.DriverIdentity.Name, c.Type, strings.Join(names, ", "))
	}
	if problem := c.NativeADBCProblem(); problem != "" {
		return problem
	}
	normalized := c.DriverIdentity.Normalized()
	c.DriverIdentity = &normalized
	return ""
}

// refErrors checks the credential references a create or update would
// store, without resolving them (#781). A reference identical to the one
// already stored is not checked again: the form echoes stored references on
// every save, and renaming a connection must not fail because the rules
// changed after its reference was saved.
func refErrors(c, existing *models.Connection) string {
	var storedPassword, storedExtra string
	if existing != nil {
		storedPassword, storedExtra = existing.PasswordRef, existing.ExtraRef
	}
	for _, f := range []struct{ field, ref, stored string }{
		{"password_ref", c.PasswordRef, storedPassword},
		{"extra_ref", c.ExtraRef, storedExtra},
	} {
		if f.ref == "" || (existing != nil && f.ref == f.stored) {
			continue
		}
		if err := secrets.ValidateRef(f.ref); err != nil {
			return f.field + ": " + err.Error()
		}
	}
	return ""
}

// problem says what keeps c from being saved, or nothing. existing is the
// stored connection that it replaces, nil for a new one.
func (h *ConnectionHandler) problem(r *http.Request, c, existing *models.Connection) string {
	for _, check := range []func() string{
		c.Problem,
		func() string { return refErrors(c, existing) },
		func() string { return driverIdentityError(c) },
		func() string { return hostKeyError(c) },
		func() string { return h.secretRefErrors(r, c) },
	} {
		if msg := check(); msg != "" {
			return msg
		}
	}
	return ""
}

// keepUnsent takes from the stored connection what an update cannot change,
// and what the request does not name. An update replaces everything else.
func keepUnsent(c, existing *models.Connection, fields map[string]json.RawMessage) {
	// The workspace says whom the credentials are encrypted for.
	c.ID = existing.ID
	c.ConnID = existing.ConnID
	c.WorkspaceID = existing.WorkspaceID
	c.CreatedAt = existing.CreatedAt
	c.UpdatedAt = time.Now()

	sent := func(field string) bool { _, ok := fields[field]; return ok }
	// The pinned driver build changes only when the request says so. A
	// client that predates the field, or simply did not send it, must not
	// unpin the connection and silently move its runs to another driver;
	// an explicit null unpins it.
	if !sent("driver_identity") {
		c.DriverIdentity = existing.DriverIdentity
	}
	// The same goes for the host key, which belongs to the server it was set
	// for.
	if movedTo(c, existing) {
		return
	}
	if !sent("host_key") {
		c.HostKey = existing.HostKey
	}
	if !sent("insecure_skip_host_key_check") {
		c.SkipHostKeyCheck = existing.SkipHostKeyCheck
	}
}

// movedTo reports whether an update points the connection at another server.
func movedTo(c, existing *models.Connection) bool {
	return c.Type != existing.Type || c.Port != existing.Port ||
		!strings.EqualFold(strings.TrimSpace(c.Host), strings.TrimSpace(existing.Host))
}

// movedSecretsProblem refuses an update that would take stored secrets to
// another server. A stored secret belongs to the server it was entered for.
// Nobody can read it back through the API, but an editor could otherwise point
// the connection at a server they control and have the next test or run send it
// there. So they have to be entered again. Extra settings are kept only when
// they are a database's driver options (sslmode and the like); for every other
// type they hold credentials: an SFTP private key, HTTP auth headers, cloud
// keys.
func movedSecretsProblem(c, existing *models.Connection) string {
	if !movedTo(c, existing) {
		return ""
	}
	const moved = "this change points the connection at a different server (its type, host or port changed), so the stored "
	if c.PasswordRef == "" && c.Password == "" && (existing.Password != "" || existing.PasswordRef != "") {
		return moved + "password is not kept: enter the password again"
	}
	driverOptions := c.Type == existing.Type && existing.ExtraIsDriverOptions()
	if !driverOptions && c.ExtraRef == "" && c.Extra == "" && (existing.Extra != "" || existing.ExtraRef != "") {
		return moved + "extra settings are not kept: enter them again"
	}
	return ""
}

// seal encrypts the secrets that were typed, for the connection's workspace.
// A reference to a secret elsewhere is stored as it is, and wins over a typed
// secret.
func (h *ConnectionHandler) seal(ctx context.Context, c *models.Connection) error {
	for _, secret := range []struct{ value, ref *string }{{&c.Password, &c.PasswordRef}, {&c.Extra, &c.ExtraRef}} {
		if *secret.ref != "" {
			*secret.value = ""
			continue
		}
		if *secret.value == "" {
			continue
		}
		sealed, err := h.crypto.EncryptInScope(ctx, c.WorkspaceID, *secret.value)
		if err != nil {
			return err
		}
		*secret.value, *secret.ref = sealed, "encrypted://"+sealed
	}
	return nil
}

// keepSecrets puts the stored secrets back where a sealed update has none. Every
// sealed secret has a reference.
func keepSecrets(c, existing *models.Connection) {
	if c.PasswordRef == "" {
		c.Password, c.PasswordRef = existing.Password, existing.PasswordRef
	}
	if c.ExtraRef == "" {
		c.Extra, c.ExtraRef = existing.Extra, existing.ExtraRef
	}
}
