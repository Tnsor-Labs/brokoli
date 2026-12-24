package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Tnsor-Labs/brokoli/pkg/mcpserver"
)

func TestCallerIP(t *testing.T) {
	const proxies = "10.0.0.0/8, 192.0.2.7,2001:db8:ff::/48"
	for name, tc := range map[string]struct {
		trusted, sender string
		forwarded       []string
		want            string
	}{
		"nothing in front": {"", "203.0.113.9:4000", nil, "203.0.113.9"},
		"IPv6":             {"", "[2001:db8::1]:443", nil, "2001:db8::1"},
		"a claim is not read without the setting": {"", "203.0.113.9:4000", []string{"1.1.1.1"}, "203.0.113.9"},
		"nor from a sender that is no proxy":      {proxies, "203.0.113.9:4000", []string{"1.1.1.1"}, "203.0.113.9"},
		"one proxy":                               {proxies, "10.1.2.3:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		"a proxy given as one address":            {proxies, "192.0.2.7:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		"an IPv6 proxy":                           {proxies, "[2001:db8:ff::1]:443", []string{"203.0.113.9"}, "203.0.113.9"},
		"two proxies":                             {proxies, "10.1.2.3:4000", []string{"203.0.113.9, 192.0.2.7"}, "203.0.113.9"},
		"the caller made up what is before it":    {proxies, "10.1.2.3:4000", []string{"1.1.1.1, 10.9.9.9, 203.0.113.9"}, "203.0.113.9"},
		"and in a header of its own":              {proxies, "10.1.2.3:4000", []string{"1.1.1.1", "203.0.113.9"}, "203.0.113.9"},
		"a proxy that says nothing":               {proxies, "10.1.2.3:4000", nil, "10.1.2.3"},
		"a proxy that says no address":            {proxies, "10.1.2.3:4000", []string{"1.1.1.1, unknown"}, "10.1.2.3"},
		"a sender without a port":                 {"", "203.0.113.9", nil, "203.0.113.9"},
		"a unix socket":                           {"", "@", nil, "@"},
	} {
		t.Run(name, func(t *testing.T) {
			address, err := callerAddress(tc.trusted)
			if err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.sender
			for _, v := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			var got string
			address(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = CallerIP(r) })).ServeHTTP(httptest.NewRecorder(), r)
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTrustedProxiesThatAreNoAddress(t *testing.T) {
	for _, value := range []string{"proxy.internal", "10.0.0.0/33", "10.0.0.1 10.0.0.2"} {
		if _, err := callerAddress(value); err == nil || !strings.Contains(err.Error(), "CIDR") {
			t.Errorf("%q: %v", value, err)
		}
	}
}

func TestRateLimitKeyCountsAnIPv6NetworkAsOneCaller(t *testing.T) {
	key := func(sender string) string {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = sender
		return RateLimitKey(r)
	}
	if a, b := key("[2001:db8:0:1::1]:1"), key("[2001:db8:0:1:ffff::2]:2"); a != b {
		t.Errorf("one network has two buckets: %s and %s", a, b)
	}
	if a, b := key("[2001:db8:0:1::1]:1"), key("[2001:db8:0:2::1]:1"); a == b {
		t.Errorf("two networks share the bucket %s", a)
	}
}

// behindProxy is a request that the proxy 10.0.0.1 passes on for caller.
func behindProxy(method, path, body, caller string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "10.0.0.1:4000"
	r.Header.Set("X-Forwarded-For", caller)
	return r
}

func TestCallersBehindAProxyHaveTheirOwnSignInLimit(t *testing.T) {
	t.Setenv("BROKOLI_TRUSTED_PROXIES", "10.0.0.0/8")
	b := newAgentBed(t)
	logged := installAuthzCapture(t)
	signIn := func(user, caller string) int {
		rec := httptest.NewRecorder()
		b.srv.router.ServeHTTP(rec, behindProxy(http.MethodPost, "/api/auth/login", fmt.Sprintf(`{"username":%q,"password":"wrong"}`, user), caller))
		return rec.Code
	}
	limited := false
	for i := range 20 {
		// The caller also claims another address each time.
		limited = signIn(fmt.Sprintf("nobody%d", i), fmt.Sprintf("1.1.1.%d, 203.0.113.9", i)) == http.StatusTooManyRequests || limited
	}
	if !limited {
		t.Error("20 sign-ins of one caller were all let through")
	}
	if code := signIn("nobody", "198.51.100.4"); code != http.StatusUnauthorized {
		t.Errorf("another caller behind the same proxy got %d, want 401", code)
	}
	if len(logged.entries) == 0 {
		t.Fatal("the failed sign-ins are not in the audit log")
	}
	if ip := logged.entries[0].IP; ip != "203.0.113.9" {
		t.Errorf("the audit log says %q", ip)
	}
}

func TestAuditRecordsTheAddressAndTheClaimApart(t *testing.T) {
	logged := installAuthzCapture(t)
	r := withAuthActor(httptest.NewRequest(http.MethodPost, "/", nil), "u1", "ada")
	r.RemoteAddr = "203.0.113.9:4000"
	r.Header.Set("X-Forwarded-For", "1.1.1.1"+strings.Repeat(" ", 400))
	AuditLog(r, "create", "pipeline", "p", nil, nil)
	entry := logged.entries[0]
	if entry.IP != "203.0.113.9" {
		t.Errorf("address %q", entry.IP)
	}
	if claim, _ := entry.Metadata["forwarded_for"].(string); !strings.HasPrefix(claim, "1.1.1.1") || len(claim) != 256 {
		t.Errorf("claim %q", claim)
	}
}

func TestToolCallsKeepTheAddressOfTheirCaller(t *testing.T) {
	address, err := callerAddress("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	var got string
	inner := address(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = CallerIP(r) }))
	outer := address(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, _, err := mcpserver.NewRouterCaller(inner, r).Do(r.Context(), http.MethodGet, "/api/pipelines", nil); err != nil {
			t.Error(err)
		}
	}))
	outer.ServeHTTP(httptest.NewRecorder(), behindProxy(http.MethodPost, "/api/mcp", "", "203.0.113.9"))
	if got != "203.0.113.9" {
		t.Errorf("the tool's request came from %q", got)
	}
}
