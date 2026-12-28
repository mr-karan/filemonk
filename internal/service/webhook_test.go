package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/outbound"
)

func TestWebhookNetworkRefusesPrivateAddresses(t *testing.T) {
	network, err := newWebhookNetwork(nil)
	if err != nil {
		t.Fatal(err)
	}
	blocked := []string{
		"0.0.0.0", "0.255.255.255", "10.0.0.1", "10.255.255.255", "100.64.0.1", "100.127.255.255",
		"127.0.0.1", "127.255.255.255", "169.254.169.254", "168.63.129.16", "172.16.0.1", "172.31.255.255",
		"192.0.0.1", "192.0.2.1", "192.88.99.1", "192.168.0.1", "192.168.255.255", "198.18.0.1", "198.19.255.255",
		"198.51.100.1", "203.0.113.1", "224.0.0.1", "239.255.255.255", "240.0.0.1", "255.255.255.255",
	}
	for _, address := range blocked {
		if err := network.Check("https", netip.MustParseAddr(address)); !errors.Is(err, outbound.ErrAddress) {
			t.Errorf("%s: got %v, want it refused", address, err)
		}
		if err := network.Check("https", netip.MustParseAddr("::ffff:"+address)); !errors.Is(err, outbound.ErrAddress) {
			t.Errorf("::ffff:%s: got %v, want it refused", address, err)
		}
	}
	for _, address := range []string{
		"::", "::1", "::127.0.0.1", "64:ff9b::7f00:1", "64:ff9b:1::1", "100::1", "2001::1", "2001:20::1", "2001:db8::1",
		"2002:7f00:1::", "3fff::1", "5f00::1", "fc00::1", "fd00:ec2::254", "fe80::1", "fe80::1%eth0", "fec0::1", "ff02::1",
	} {
		if err := network.Check("https", netip.MustParseAddr(address)); !errors.Is(err, outbound.ErrAddress) {
			t.Errorf("%s: got %v, want it refused", address, err)
		}
	}
	for _, address := range []string{
		"1.1.1.1", "9.255.255.255", "11.0.0.0", "100.63.255.255", "100.128.0.0", "172.15.255.255", "172.32.0.0",
		"192.167.255.255", "223.255.255.255", "2606:4700:4700::1111", "2a00:1450:4001:80b::200e",
	} {
		if err := network.Check("https", netip.MustParseAddr(address)); err != nil {
			t.Errorf("%s over HTTPS: %v", address, err)
		}
		if err := network.Check("http", netip.MustParseAddr(address)); !errors.Is(err, outbound.ErrPlainHTTP) {
			t.Errorf("%s over HTTP: got %v, want it refused", address, err)
		}
	}
}

func TestWebhookNetworkAllowsOnlyConfiguredRanges(t *testing.T) {
	network, err := newWebhookNetwork([]string{"10.1.0.0/16", "fd12::/16"})
	if err != nil {
		t.Fatal(err)
	}
	for address, allowed := range map[string]bool{
		"10.1.2.3": true, "::ffff:10.1.2.3": true, "fd12::1": true, "10.2.0.1": false, "127.0.0.1": false, "fd13::1": false,
	} {
		for _, scheme := range []string{"http", "https"} {
			if err := network.Check(scheme, netip.MustParseAddr(address)); (err == nil) != allowed {
				t.Errorf("%s over %s: got %v, want allowed = %t", address, scheme, err, allowed)
			}
		}
	}
	for _, entry := range []string{"10.0.0.1", "10.0.0.0/33", "private", "::ffff:10.0.0.0/104", ""} {
		if _, err := newWebhookNetwork([]string{entry}); err == nil {
			t.Errorf("webhooks.allowed_ranges accepted %q", entry)
		}
	}
}

func TestWebhookURLValidation(t *testing.T) {
	closed, _ := newWebhookNetwork(nil)
	open, _ := newWebhookNetwork([]string{"10.0.0.0/8"})
	for _, target := range []string{
		"", "example.com/hook", "https://", "https:///hook", "ftp://example.com", "http://example.com/hook",
		"https://user:pass@example.com/", "https://example.com/#part", "https://127.0.0.1/", "https://[::1]/",
		"https://[::ffff:10.0.0.1]/", "https://169.254.169.254/latest", "https://example.com/" + strings.Repeat("a", 2048),
	} {
		if err := closed.checkURL(target); err == nil {
			t.Errorf("accepted %q", target)
		}
	}
	for _, target := range []string{"https://example.com/hook?key=value", "https://example.com:8443", "https://1.1.1.1/"} {
		if err := closed.checkURL(target); err != nil {
			t.Errorf("refused %q: %v", target, err)
		}
	}
	if err := open.checkURL("http://10.0.0.1/hook"); err != nil {
		t.Errorf("refused plain HTTP to an allowed range: %v", err)
	}
	if err := open.checkURL("http://1.1.1.1/hook"); err == nil {
		t.Error("accepted plain HTTP to a public address")
	}
}

// changingDNS answers the first lookup of a name with a public address and
// every later one with 127.0.0.1.
func changingDNS(t *testing.T) *net.Resolver {
	t.Helper()
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() {
		answers := 0
		query := make([]byte, 1500)
		for {
			n, client, err := server.ReadFrom(query)
			if err != nil {
				return
			}
			end := 12
			for end < n && query[end] != 0 {
				end += int(query[end]) + 1
			}
			end += 5 // the root label, then the type and class
			if end > n {
				continue
			}
			reply := append([]byte{}, query[:end]...)
			copy(reply[2:12], []byte{0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0})
			if query[end-3] == 1 { // an A record; AAAA gets no answer
				address := []byte{127, 0, 0, 1}
				if answers == 0 {
					address = []byte{1, 1, 1, 1}
				}
				answers++
				reply[7] = 1
				reply = append(append(reply, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4), address...)
			}
			_, _ = server.WriteTo(reply, client)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, "udp", server.LocalAddr().String())
	}}
}

func TestWebhookChecksTheAddressItConnectsTo(t *testing.T) {
	var requests atomic.Int32
	receiver := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer receiver.Close()
	_, port, err := net.SplitHostPort(receiver.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	network, _ := newWebhookNetwork(nil)
	resolver := changingDNS(t)

	const name = "changing.example."
	addresses, err := resolver.LookupNetIP(t.Context(), "ip4", name)
	if err != nil {
		t.Fatal(err)
	}
	if len(addresses) != 1 || network.Check("https", addresses[0]) != nil {
		t.Fatalf("the first lookup answered %v, want an address that passes the check", addresses)
	}

	response, err := network.Client("https", resolver, webhookTimeout).Post("https://"+net.JoinHostPort(name, port), "application/json", nil)
	if err == nil {
		_ = response.Body.Close()
	}
	if !errors.Is(err, outbound.ErrAddress) {
		t.Errorf("got %v, want the address refused", err)
	}
	if reason := webhookFailureReason(err); reason != "address is not allowed" {
		t.Errorf("reason = %q", reason)
	}
	if requests.Load() != 0 {
		t.Error("the private receiver got the request")
	}
}

func TestWebhookIgnoresProxyAndRedirects(t *testing.T) {
	var followed atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Add(1) }))
	defer private.Close()
	t.Setenv("HTTP_PROXY", private.URL)
	receiver := httptest.NewServer(http.RedirectHandler(private.URL, http.StatusTemporaryRedirect))
	defer receiver.Close()

	network, _ := newWebhookNetwork([]string{"127.0.0.0/8"})
	client := network.Client("http", nil, webhookTimeout)
	response, err := client.Post(receiver.URL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusTemporaryRedirect || followed.Load() != 0 {
		t.Errorf("status = %d after %d followed requests, want the redirect itself", response.StatusCode, followed.Load())
	}
	if client.Transport.(*http.Transport).Proxy != nil {
		t.Error("the client uses a proxy")
	}
}

func TestWebhookSignature(t *testing.T) {
	id, now, body := uuid.New(), time.Now(), []byte(`{"version":1}`)
	secrets := webhookSecrets{Current: newWebhookSecret(), Previous: newWebhookSecret(), PreviousUntil: now.Add(time.Hour)}
	expected := func(secret string) string {
		key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
		if err != nil || len(key) != 32 {
			t.Fatalf("secret holds %d bytes, %v", len(key), err)
		}
		mac := hmac.New(sha256.New, key)
		_, _ = fmt.Fprintf(mac, "%s.%d.%s", id, now.Unix(), body)
		return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	got, err := secrets.sign(id, now, body)
	if err != nil {
		t.Fatal(err)
	}
	if want := expected(secrets.Current) + " " + expected(secrets.Previous); got != want {
		t.Errorf("during a replacement the signature is %q, want %q", got, want)
	}
	secrets.PreviousUntil = now
	if got, err = secrets.sign(id, now, body); err != nil || got != expected(secrets.Current) {
		t.Errorf("after a replacement the signature is %q, %v; want only the new one", got, err)
	}
	if _, err := (webhookSecrets{Current: "whsec_"}).sign(id, now, body); err == nil {
		t.Error("signed with an empty secret")
	}
}

func TestWebhookSecretsAreRedacted(t *testing.T) {
	secrets := webhookSecrets{Current: newWebhookSecret(), Previous: newWebhookSecret()}
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("secrets", "value", secrets)
	for _, output := range []string{fmt.Sprintf("%v %+v %#v %s", secrets, secrets, secrets, secrets), logged.String()} {
		if strings.Contains(output, "whsec_") {
			t.Errorf("output shows a secret: %s", output)
		}
	}
}

func TestWebhookSecretIsBoundToItsEndpoint(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	keys, err := NewEncryptionKeyring(key, "")
	if err != nil {
		t.Fatal(err)
	}
	webhooks, err := NewWebhookService(nil, keys, config.WebhooksConfig{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	secrets := webhookSecrets{Current: newWebhookSecret()}
	sealed, err := webhooks.seal(id, secrets)
	if err != nil {
		t.Fatal(err)
	}
	if envelope, _ := json.Marshal(sealed); strings.Contains(string(envelope), "whsec_") {
		t.Error("the envelope holds the secret in plain text")
	}
	if opened, err := webhooks.open(id, sealed); err != nil || opened != secrets {
		t.Errorf("could not read the secret back: %v", err)
	}
	if _, err := webhooks.open(uuid.New(), sealed); err == nil {
		t.Error("another endpoint can read the secret")
	}
}
