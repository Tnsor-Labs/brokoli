package api

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/go-chi/chi/v5/middleware"
)

// CallerIP is the address that a request came from, without the port: what a
// limit counts by and what the audit log records.
//
// It is the sender of the connection, or, when that is one of the proxies in
// BROKOLI_TRUSTED_PROXIES, the caller that the proxies name in
// X-Forwarded-For. Anyone can send that header, so without the setting it is
// not read.
func CallerIP(r *http.Request) string {
	if ip := middleware.GetClientIP(r.Context()); ip != "" {
		return ip
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// callerAddress is the middleware that CallerIP reads from. trustedProxies is
// a list of addresses and CIDR ranges, separated by commas.
func callerAddress(trustedProxies string) (func(http.Handler) http.Handler, error) {
	var ranges []string
	for entry := range strings.SplitSeq(trustedProxies, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(entry)
		if err != nil {
			addr, addrErr := netip.ParseAddr(entry)
			if addrErr != nil {
				return nil, fmt.Errorf("%q is not an IP address or a CIDR range such as 10.0.0.0/8", entry)
			}
			prefix = netip.PrefixFrom(addr.Unmap(), addr.Unmap().BitLen())
		}
		ranges = append(ranges, prefix.String())
	}
	if len(ranges) == 0 {
		return middleware.ClientIPFromRemoteAddr, nil
	}
	return middleware.ClientIPFromXFF(ranges...), nil
}
