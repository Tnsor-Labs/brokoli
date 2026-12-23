package secretstore

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Tnsor-Labs/brokoli/pkg/netguard"
)

// What the providers that speak a secret manager's HTTP API directly share.

// maxResponse bounds a response body.
const maxResponse = 1 << 20

// serviceAccountTokenPath is the file holding the Kubernetes service-account
// token ambient auth presents. A variable for tests; never a setting: a
// store whose author chose the path could have the worker send any file it
// can read to an address the author also chose.
var serviceAccountTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token" // #nosec G101 -- a path, not a credential

func serviceAccountToken() (string, error) {
	jwt, err := os.ReadFile(serviceAccountTokenPath)
	if err != nil {
		return "", fmt.Errorf("ambient auth reads this machine's Kubernetes service-account token, and there is none (%v)", err)
	}
	return strings.TrimSpace(string(jwt)), nil
}

// serverAddress parses and checks the server address: https, or http only
// to a loopback host (a dev server); no credentials, query or fragment.
// example says what the address is, for the error when it is missing.
func serverAddress(raw, example string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("settings.address is required: " + example)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("settings.address %q is not a URL", raw)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("settings.address %q may not carry credentials, a query or a fragment", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !loopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("settings.address %q: plain http is allowed only for a loopback dev server; use https", raw)
		}
	default:
		return nil, fmt.Errorf("settings.address %q: the scheme must be https", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u, nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// sameHostClient is the outbound-policy client (ADR-022) with one more
// rule: a redirect may not leave the configured server. Go copies custom
// headers such as X-Vault-Token to every redirect target, whatever its
// host, and repeats the body of a login on a 307, so a redirect elsewhere
// would hand the credential to that host. The servers never need one: a
// Vault standby, for example, forwards requests to the active node.
func sameHostClient(provider string, addr *url.URL) *http.Client {
	c := netguard.Outbound().Client(30 * time.Second)
	policy := c.CheckRedirect
	c.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != addr.Scheme || req.URL.Host != addr.Host {
			return fmt.Errorf("%s: refusing a redirect away from %s://%s", provider, addr.Scheme, addr.Host)
		}
		return policy(req, via)
	}
	return c
}
