package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	webhookTimeout      = 10 * time.Second
	webhookAnswerLimit  = 16 << 10
	webhookMaxURLLength = 2048
)

var (
	errWebhookAddress   = errors.New("address is not allowed")
	errWebhookPlainHTTP = errors.New("plain HTTP is only allowed to the configured private ranges")
)

// Special-purpose ranges from the IANA registries that a webhook must not
// reach. In IPv6 everything outside 2000::/3 is refused before this list.
var webhookBlockedRanges = parsePrefixes(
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

// webhookNetwork decides which addresses a webhook may reach.
type webhookNetwork struct {
	allowed []netip.Prefix
}

func newWebhookNetwork(allowedRanges []string) (webhookNetwork, error) {
	var network webhookNetwork
	for _, raw := range allowedRanges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || prefix.Addr().Is4In6() {
			return network, fmt.Errorf("webhooks.allowed_ranges entry %q must be a range such as 10.0.0.0/8 or fd00::/8", raw)
		}
		network.allowed = append(network.allowed, prefix)
	}
	return network, nil
}

func (n webhookNetwork) check(scheme string, addr netip.Addr) error {
	addr = addr.Unmap()
	contains := func(prefix netip.Prefix) bool { return prefix.Contains(addr) }
	switch {
	case slices.ContainsFunc(n.allowed, contains):
		return nil
	case scheme != "https":
		return errWebhookPlainHTTP
	case addr.Is6() && !globalIPv6.Contains(addr), slices.ContainsFunc(webhookBlockedRanges, contains):
		return errWebhookAddress
	default:
		return nil
	}
}

// client checks the address the socket connects to, after the DNS lookup, so
// a name that changes its answer gains nothing.
func (n webhookNetwork) client(scheme string, resolver *net.Resolver) *http.Client {
	dialer := &net.Dialer{
		Resolver: resolver,
		Control: func(_, address string, _ syscall.RawConn) error {
			target, err := netip.ParseAddrPort(address)
			if err != nil {
				return errWebhookAddress
			}
			return n.check(scheme, target.Addr())
		},
	}
	return &http.Client{
		Timeout:       webhookTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			// A proxy would hide the real address from the check.
			Proxy:                  nil,
			DialContext:            dialer.DialContext,
			DisableKeepAlives:      true,
			DisableCompression:     true,
			MaxResponseHeaderBytes: webhookAnswerLimit,
		},
	}
}

// checkURL returns an error a project admin can act on. Names are resolved and
// checked at every delivery instead.
func (n webhookNetwork) checkURL(raw string) error {
	if len(raw) > webhookMaxURLLength {
		return errors.New("url is too long")
	}
	target, err := url.Parse(raw)
	if err != nil || target.Hostname() == "" {
		return errors.New("url must be an address such as https://example.com/hook")
	}
	switch target.Scheme {
	case "https":
	case "http":
		if len(n.allowed) == 0 {
			return errors.New("url must use https")
		}
	default:
		return errors.New("url must use https")
	}
	if target.User != nil {
		return errors.New("url must not contain a username or password")
	}
	if strings.Contains(raw, "#") {
		return errors.New("url must not contain a fragment")
	}
	if addr, err := netip.ParseAddr(target.Hostname()); err == nil {
		if err := n.check(target.Scheme, addr); err != nil {
			return fmt.Errorf("url cannot be used: %w", err)
		}
	}
	return nil
}

// webhookFailureReason is short and fixed, so neither the delivery list nor
// the log repeats an address or anything the receiver said.
func webhookFailureReason(err error) string {
	var dnsError *net.DNSError
	var certificateError *tls.CertificateVerificationError
	var hostnameError x509.HostnameError
	var recordError tls.RecordHeaderError
	switch {
	case errors.Is(err, errWebhookAddress):
		return errWebhookAddress.Error()
	case errors.Is(err, errWebhookPlainHTTP):
		return errWebhookPlainHTTP.Error()
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "no answer within 10 seconds"
	case errors.As(err, &dnsError):
		return "host name not found"
	case errors.As(err, &certificateError), errors.As(err, &hostnameError), errors.As(err, &recordError):
		return "secure connection failed"
	default:
		return "connection failed"
	}
}
