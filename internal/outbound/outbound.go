// Package outbound limits which addresses the server connects to when someone
// else chooses the URL.
package outbound

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

var (
	ErrAddress   = errors.New("address is not allowed")
	ErrPlainHTTP = errors.New("plain HTTP is only allowed to the configured private ranges")
)

const maxHeaderBytes = 16 << 10

// Special-purpose ranges from the IANA registries that a request must not
// reach. In IPv6 everything outside 2000::/3 is refused before this list.
var blockedRanges = parsePrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	"168.63.129.16/32", // Azure's metadata service, a public address
	"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
)

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func parsePrefixes(ranges ...string) []netip.Prefix {
	prefixes := make([]netip.Prefix, len(ranges))
	for i, r := range ranges {
		prefixes[i] = netip.MustParsePrefix(r)
	}
	return prefixes
}

// Network allows public addresses over HTTPS, and Allowed over any scheme.
type Network struct {
	Allowed []netip.Prefix
}

func (n Network) Check(scheme string, addr netip.Addr) error {
	addr = addr.Unmap()
	contains := func(prefix netip.Prefix) bool { return prefix.Contains(addr) }
	switch {
	case slices.ContainsFunc(n.Allowed, contains):
		return nil
	case scheme != "https":
		return ErrPlainHTTP
	case addr.Is6() && !globalIPv6.Contains(addr), slices.ContainsFunc(blockedRanges, contains):
		return ErrAddress
	default:
		return nil
	}
}

// Client checks the address the socket connects to, after the DNS lookup, so
// a name that changes its answer gains nothing. It does not follow redirects.
func (n Network) Client(scheme string, resolver *net.Resolver, timeout time.Duration) *http.Client {
	dialer := &net.Dialer{
		Resolver: resolver,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil {
				return ErrAddress
			}
			return n.Check(scheme, target.Addr())
		},
	}
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			// A proxy would hide the real address from the check.
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: maxHeaderBytes,
		},
	}
}
