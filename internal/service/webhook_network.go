package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/outbound"
)

const (
	webhookTimeout      = 10 * time.Second
	webhookAnswerLimit  = 16 << 10
	webhookMaxURLLength = 2048
)

// webhookNetwork decides which addresses a webhook may reach.
type webhookNetwork struct{ outbound.Network }

func newWebhookNetwork(allowedRanges []string) (webhookNetwork, error) {
	allowed := make([]netip.Prefix, 0, len(allowedRanges))
	for _, raw := range allowedRanges {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(raw))
		if err != nil || prefix.Addr().Is4In6() {
			return webhookNetwork{}, fmt.Errorf("webhooks.allowed_ranges entry %q must be a range such as 10.0.0.0/8 or fd00::/8", raw)
		}
		allowed = append(allowed, prefix)
	}
	return webhookNetwork{outbound.Network{Allowed: allowed}}, nil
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
		if len(n.Allowed) == 0 {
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
		if err := n.Check(target.Scheme, addr); err != nil {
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
	case errors.Is(err, outbound.ErrAddress):
		return outbound.ErrAddress.Error()
	case errors.Is(err, outbound.ErrPlainHTTP):
		return outbound.ErrPlainHTTP.Error()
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
