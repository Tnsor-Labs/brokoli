package netguard

import (
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// Traffic that is recorded today can be decrypted by a quantum computer that
// exists later, unless its key exchange is a post-quantum one. A server that
// offers nothing else shows whether an outgoing connection has it: a list of
// curves in the client, or tlsmlkem=0 in go.mod, takes it away without a word.
// See docs/cryptography.md.
func TestOutgoingRequestsHaveAPostQuantumKeyExchange(t *testing.T) {
	for _, curve := range []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768} {
		t.Run(curve.String(), func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, r.TLS.CurveID.String())
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.TLS = &tls.Config{CurvePreferences: []tls.CurveID{curve}}
			srv.StartTLS()
			defer srv.Close()

			client := Policy{AllowLoopback: true}.Client(10 * time.Second)
			config := BaseTransport(client).TLSClientConfig.Clone() // with what Client set, if anything
			if config == nil {
				config = &tls.Config{}
			}
			config.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			BaseTransport(client).TLSClientConfig = config
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Fatalf("no post-quantum key exchange: %v", err)
			}
			defer resp.Body.Close()
			if got, _ := io.ReadAll(resp.Body); string(got) != curve.String() {
				t.Errorf("key exchange %s, want %s", got, curve)
			}
		})
	}
}
