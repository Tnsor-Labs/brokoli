package store

import (
	"crypto/tls"
	"io"
	"net"
	"net/http/httptest"
	"testing"
)

// The connection to the metadata database carries every stored credential, so
// it must not have a key exchange that can be broken later from a recording.
// See docs/cryptography.md.
func TestPostgresConnectionHasAPostQuantumKeyExchange(t *testing.T) {
	https := httptest.NewTLSServer(nil) // for its certificate
	defer https.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	type handshake struct {
		curve tls.CurveID
		err   error
	}
	first := make(chan handshake, 1)
	go func() {
		conn, err := l.Accept()
		if err != nil {
			first <- handshake{err: err}
			return
		}
		defer conn.Close()
		if _, err := io.ReadFull(conn, make([]byte, 8)); err != nil { // SSLRequest
			first <- handshake{err: err}
			return
		}
		_, _ = conn.Write([]byte("S"))
		c := tls.Server(conn, &tls.Config{
			Certificates:     https.TLS.Certificates,
			CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		})
		err = c.Handshake()
		first <- handshake{c.ConnectionState().CurveID, err}
	}()

	db, err := openPostgres(ensureMetadataSSLMode("postgres://u@" + l.Addr().String() + "/db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_ = db.Ping() // fails: nothing answers after the handshake
	if got := <-first; got.err != nil || got.curve != tls.X25519MLKEM768 {
		t.Errorf("key exchange %s, error %v; want %s", got.curve, got.err, tls.X25519MLKEM768)
	}
}
