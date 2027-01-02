package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/engine"
	"github.com/Tnsor-Labs/brokoli/models"
	"github.com/Tnsor-Labs/brokoli/pkg/identity"
	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
	"github.com/Tnsor-Labs/brokoli/pkg/secrets"
	"github.com/Tnsor-Labs/brokoli/pkg/sftpclient"
)

func (h *ConnectionHandler) Test(w http.ResponseWriter, r *http.Request) {
	c, ok := h.find(w, r)
	if !ok {
		return
	}
	// Audit the credential access: testing a stored connection decrypts and
	// uses its secret (ResolveCredentials below, or the native driver path),
	// so a signed-in actor reaching a stored credential leaves a record. Only
	// the fact of access is recorded; the secret value never is.
	AuditLog(r, "secret.connection_accessed", "connection", c.ConnID, nil, map[string]any{"reason": "connection_test"})
	// A connection read through a native driver is tested through one: the
	// isolated worker loads the pinned build and runs a trivial query, as
	// a run would. Testing it through database/sql would test a different
	// driver from the one its runs use.
	if engine.IsNativeADBCConnection(c) {
		writeJSON(w, http.StatusOK, h.testNative(r.Context(), c))
		return
	}

	// Resolve the credentials the way a run does (#752). This used to
	// decrypt Password and Extra directly, so a connection whose
	// credentials are references (env://, vault://, k8s://) was tested with
	// none, and failed the test while runs using it worked -- or passed it
	// against a server that accepts no password. A reference that cannot be
	// resolved fails the test with the message the run would fail with.
	//
	// The plaintext extra goes back onto the connection as well as into
	// the parsed map: the HTTP paths below take the map, but BuildURI reads
	// c.Extra for driver options. An encrypted blob there parses as
	// nothing, which once silently dropped sslmode, so a connection set to
	// "sslmode": "require" tested green against a server with TLS off.
	if err := h.creds.ResolveCredentials(c); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "error": err.Error()})
		return
	}
	var extra map[string]any
	if c.Extra != "" {
		json.Unmarshal([]byte(c.Extra), &extra)
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	writeJSON(w, http.StatusOK, withResolvedHereNote(h.testResolved(ctx, c, extra), c))
}

// resolvedHereNote is added to a test of a connection whose credentials
// come from the server's environment, Vault or Kubernetes: the test ran on
// this server, and a run resolves references on whichever machine runs the
// node, with that machine's environment and allowlists.
const resolvedHereNote = "Credential references were resolved on this server. " +

	"A run resolves them on the machine that runs the node, which needs the same variables, allowlists and access."

// withOpenTrafficNote tells whoever tests a connection that its traffic is not
// encrypted, unless it does not leave this machine. And if the test failed with
// encryption that the connection did not ask for, that this may be why.
func withOpenTrafficNote(result map[string]any, c *models.Connection) map[string]any {
	encrypted, known := result["encrypted"].(bool)
	option, value := c.TLSOption()
	if result["success"] == false && c.TLSByDefault() {
		addNote(result, fmt.Sprintf("Connections are encrypted here unless they say otherwise. "+
			"If this server has no TLS, set the option %q on the connection.", option))
		return result
	}
	if !known || encrypted || option == "" || isThisMachine(c.Host) {
		return result
	}
	addNote(result, fmt.Sprintf("The traffic to this server is not encrypted: what is read and written can be seen on the way. "+
		"Set the option %q to %q to encrypt it.", option, value))
	return result
}

// isThisMachine reports whether host is this machine, as a name, an address or
// the folder of a Unix socket.
func isThisMachine(host string) bool {
	host = strings.TrimSpace(host)
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return strings.EqualFold(host, "localhost") || strings.HasPrefix(host, "/") || ip != nil && ip.IsLoopback()
}

func addNote(result map[string]any, note string) {
	if before, _ := result["note"].(string); before != "" {
		note = before + " " + note
	}
	result["note"] = note
}

func withResolvedHereNote(result map[string]any, c *models.Connection) map[string]any {
	for _, ref := range []string{c.PasswordRef, c.ExtraRef} {
		if ref != "" && !strings.HasPrefix(ref, "encrypted://") {
			addNote(result, resolvedHereNote)
			break
		}
	}
	return result
}

// testResolved tests a connection whose credentials are already resolved.
func (h *ConnectionHandler) testResolved(ctx context.Context, c *models.Connection, extra map[string]any) map[string]any {
	switch c.Type {
	case models.ConnTypeSQLite:
		return testDBConnection(ctx, c.Host)
	case models.ConnTypePostgres, models.ConnTypeRedshift, models.ConnTypeMySQL, models.ConnTypeClickHouse,
		models.ConnTypeMSSQL, models.ConnTypeSnowflake, models.ConnTypeOracle, models.ConnTypeDatabricks:
		return withOpenTrafficNote(testDBConnection(ctx, c.BuildURI()), c)
	case models.ConnTypeHTTP:
		return testHTTPAuth(ctx, c, extra)
	case models.ConnTypeSFTP:
		return testSSH(ctx, c)
	case models.ConnTypeS3:
		return testS3(ctx, extra)
	case models.ConnTypeAzureBlob:
		return testAzureBlob(ctx, extra)
	case models.ConnTypeGCS:
		return h.testGCS(ctx, c)
	case models.ConnTypeBigQuery:
		return h.testBigQuery(ctx, c)
	default:
		// Generic: try HTTP GET if it looks like a URL, otherwise TCP
		return testGeneric(ctx, c, extra)
	}
}

func (h *ConnectionHandler) testBigQuery(ctx context.Context, c *models.Connection) map[string]any {
	// c.Extra was resolved by the test handler through the same path a run
	// uses; it is passed to the backend directly, never through a config.
	// An oidc connection is tested with the deployment's token source, for
	// the connection's own workspace and ID, as a run would be.
	req := identity.TokenRequest{WorkspaceID: c.WorkspaceID, SubjectKind: "connection", SubjectID: c.ID}
	if err := engine.CheckBigQueryConnection(ctx, c.BuildURI(), nil, c.Extra, h.tokens, req); err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}
	return map[string]any{"success": true}
}

func testDBConnection(ctx context.Context, uri string) map[string]any {
	driver, dsn, err := engine.DetectDriver(uri)
	if err != nil {
		return map[string]any{
			"success": false,
			"error":   err.Error(),
		}
	}
	return testDBReal(ctx, driver, dsn)
}

// testDBReal actually opens a DB connection and pings it.
func testDBReal(ctx context.Context, driver, dsn string) map[string]any {
	db, err := sql.Open(driver, dsn)
	if err != nil {
		// #nosec G706 -- driver is one of the server's registered names, and the
		// error has its DSN redacted.
		log.Printf("Connection test failed (open %q): %v", driver, engine.RedactDSNError(err, dsn))
		return map[string]any{
			"success": false,
			"error":   "connection test failed — check server logs for details",
			"driver":  driver,
		}
	}
	defer db.Close()

	if err := db.PingContext(ctx); err != nil {
		// #nosec G706 -- as above.
		log.Printf("Connection test failed (ping %q): %v", driver, engine.RedactDSNError(err, dsn))
		return map[string]any{
			"success": false,
			"error":   "connection test failed — check server logs for details",
			"driver":  driver,
		}
	}
	result := map[string]any{
		"success": true,
		"message": fmt.Sprintf("Connected successfully (%s)", driver),
		"driver":  driver,
	}
	if encrypted, known := engine.TrafficEncrypted(ctx, db, driver, dsn); known {
		result["encrypted"] = encrypted
	}
	return result
}

// testHTTPAuth sends a GET request with full auth headers to verify credentials.
func testHTTPAuth(ctx context.Context, c *models.Connection, extra map[string]any) map[string]any {
	url := c.BuildURI()

	// #nosec G704 -- testing a stored connection means requesting its URL;
	// the client below is netguard.Outbound, which refuses private and
	// metadata targets.
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Invalid URL: %v", err),
		}
	}

	// Basic auth
	if c.Login != "" {
		req.SetBasicAuth(c.Login, c.Password)
	}

	// Custom headers from extra
	if extra != nil {
		if headers, ok := extra["headers"].(map[string]any); ok {
			for k, v := range headers {
				if sv, ok := v.(string); ok {
					req.Header.Set(k, sv)
				}
			}
		}
	}

	client := netguard.Outbound().Client(5 * time.Second)
	resp, err := client.Do(req) // #nosec G704 -- netguard.Outbound, see above
	if err != nil {
		if errors.Is(err, netguard.ErrBlockedTarget) {
			return map[string]any{
				"success": false,
				"error":   "blocked: " + err.Error(),
			}
		}
		return map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Request failed: %v", err),
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Authentication failed (HTTP %d) — check credentials/API keys", resp.StatusCode),
		}
	}
	if resp.StatusCode >= 500 {
		return map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Server error (HTTP %d)", resp.StatusCode),
		}
	}
	return map[string]any{
		"success": true,
		"message": fmt.Sprintf("Authenticated successfully (HTTP %d)", resp.StatusCode),
	}
}

// testSSH checks an sftp connection the way a run uses it (ADR-040): dial
// through the outbound policy, verify the host key, authenticate, open the
// SFTP subsystem, and confirm the base directory exists. It used to read
// the SSH banner and stop, so a wrong password tested green. An unknown
// host key fails with the key the server presented, returned as host_key,
// so configuring it is one copy and paste once verified out of band.
func testSSH(ctx context.Context, c *models.Connection) map[string]any {
	cfg, err := engine.SFTPConfig(c)
	if err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}
	if deadline, ok := ctx.Deadline(); ok {
		cfg.Timeout = time.Until(deadline)
	}
	client, err := sftpclient.Dial(ctx, cfg)
	if err != nil {
		result := map[string]any{"success": false, "error": err.Error()}
		if hk, ok := errors.AsType[*sftpclient.HostKeyError](err); ok {
			result["host_key"] = hk.Presented
		}
		return result
	}
	defer client.Close() //nolint:errcheck

	dir, err := client.CheckBaseDir()
	if err != nil {
		return map[string]any{"success": false, "error": err.Error(), "host_key": client.HostKey}
	}
	checked := "host key verified"
	if cfg.InsecureSkipHostKeyCheck {
		checked = "host key NOT checked, because insecure_skip_host_key_check is set"
	}
	return map[string]any{
		"success":  true,
		"message":  fmt.Sprintf("Signed in as %s over SFTP (%s); base directory %s exists", cfg.User, checked, dir),
		"host_key": client.HostKey,
	}
}

// testS3 validates S3 credentials against the configured bucket.
func testS3(ctx context.Context, extra map[string]any) map[string]any {
	if extra == nil {
		return map[string]any{"success": false, "error": "No extra config — set bucket and region"}
	}
	err := engine.TestS3Connection(ctx, extra)
	if err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}
	return map[string]any{"success": true, "message": "Authenticated successfully against the S3 bucket"}
}

// testAzureBlob authenticates against the configured container and lists
// it, through the same client file nodes use at runtime, so a wrong key
// or a missing container fails here rather than in a pipeline (#680).
func testAzureBlob(ctx context.Context, extra map[string]any) map[string]any {
	if extra == nil {
		return map[string]any{"success": false, "error": "No extra config — set account, container, and key or sas_token"}
	}
	if err := engine.TestAzureBlobConnection(ctx, extra); err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}
	return map[string]any{"success": true, "message": "Authenticated and listed the Azure Blob container"}
}

// testGCS authenticates and lists one object in the configured bucket,
// through the same client file nodes use. An oidc connection gets the
// deployment's token source, for the connection's own workspace and ID.
func (h *ConnectionHandler) testGCS(ctx context.Context, c *models.Connection) map[string]any {
	req := identity.TokenRequest{WorkspaceID: c.WorkspaceID, SubjectKind: "connection", SubjectID: c.ID}
	if err := engine.TestGCSConnection(ctx, c.Extra, h.tokens, req); err != nil {
		return map[string]any{"success": false, "error": err.Error()}
	}
	return map[string]any{"success": true, "message": "Authenticated and listed the GCS bucket"}
}

// testGeneric tries the best test for a generic connection.
func testGeneric(ctx context.Context, c *models.Connection, extra map[string]any) map[string]any {
	// If extra has a webhook_url, try an authenticated request to it
	if extra != nil {
		if webhookURL, ok := extra["webhook_url"].(string); ok && webhookURL != "" {
			req, err := http.NewRequestWithContext(ctx, "POST", webhookURL, strings.NewReader("{}"))
			if err != nil {
				return map[string]any{
					"success": false,
					"error":   fmt.Sprintf("Invalid webhook URL: %v", err),
				}
			}
			req.Header.Set("Content-Type", "application/json")

			client := netguard.Outbound().Client(5 * time.Second)
			resp, err := client.Do(req)
			if err != nil {
				if errors.Is(err, netguard.ErrBlockedTarget) {
					return map[string]any{
						"success": false,
						"error":   "blocked: " + err.Error(),
					}
				}
				return map[string]any{
					"success": false,
					"error":   fmt.Sprintf("Webhook request failed: %v", err),
				}
			}
			defer resp.Body.Close()

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				return map[string]any{
					"success": true,
					"message": fmt.Sprintf("Webhook responded (HTTP %d)", resp.StatusCode),
				}
			}
			return map[string]any{
				"success": false,
				"error":   fmt.Sprintf("Webhook returned HTTP %d — check URL and credentials", resp.StatusCode),
			}
		}
	}

	// Fallback: TCP port check
	if c.Host == "" {
		return map[string]any{
			"success": false,
			"error":   "No host or webhook_url configured — cannot test",
		}
	}
	port := c.Port
	if port == 0 {
		port = 80
	}
	addr := fmt.Sprintf("%s:%d", c.Host, port)
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return map[string]any{
			"success": false,
			"error":   fmt.Sprintf("Cannot reach %s: %v", addr, err),
		}
	}
	conn.Close()
	return map[string]any{
		"success": true,
		"message": fmt.Sprintf("Host %s reachable (TCP)", addr),
	}
}

// nativeTestTimeout covers starting the worker, loading the driver and one
// round trip; a driver load alone can take a second or two.
const nativeTestTimeout = 30 * time.Second

func (h *ConnectionHandler) testNative(ctx context.Context, c *models.Connection) map[string]any {
	fail := func(err error) map[string]any {
		return map[string]any{"success": false, "error": err.Error()}
	}
	var worker engine.NativeADBCRunner
	if h.nativeWorker != nil {
		worker = h.nativeWorker()
	}
	if worker == nil {
		return fail(fmt.Errorf("this server has no isolated native worker configured, so it cannot test a connection that reads through a native driver"))
	}
	ctx, cancel := context.WithTimeout(ctx, nativeTestTimeout)
	defer cancel()
	conn := *c
	request, err := h.creds.NativeRequest(ctx, &conn, secrets.Scope{WorkspaceID: conn.WorkspaceID})
	if err != nil {
		return fail(err)
	}
	request.Query = nativeTestQuery(conn.Type)
	if _, err := worker.RunNativeADBC(ctx, *request, io.Discard); err != nil {
		return fail(err)
	}
	return map[string]any{
		"success": true,
		"message": fmt.Sprintf("Connected successfully through native driver %s %s", request.Driver.Name, request.Driver.Version),
	}
}

// nativeTestQuery is the cheapest query that proves a connection works.
// Oracle before 23ai requires a FROM clause.
func nativeTestQuery(kind models.ConnectionType) string {
	if kind == models.ConnTypeOracle {
		return "SELECT 1 FROM dual"
	}
	return "SELECT 1"
}
