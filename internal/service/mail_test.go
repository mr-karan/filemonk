package service

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/repository"
)

// TestBuildMessageRefusesHeaderInjection covers the one place headers are
// assembled.
//
// The sender's display name comes from a value an administrator typed. A
// newline in it, concatenated into a message, lets whoever controls that value
// add headers of their own — a Bcc to somewhere else being the obvious one, on
// mail that legitimately carries password-reset links.
//
// Rejected rather than stripped: silently altering the value hides the
// attempt, and none of these fields has a legitimate newline in it.
func TestBuildMessageRefusesHeaderInjection(t *testing.T) {
	inject := "Evil\r\nBcc: attacker@elsewhere.test"

	cases := map[string]struct{ name, from, to, subject string }{
		"sender name":    {inject, "a@b.test", "c@d.test", "Subject"},
		"sender address": {"FileMonk", "a@b.test\r\nBcc: x@y.test", "c@d.test", "Subject"},
		"recipient":      {"FileMonk", "a@b.test", "c@d.test\r\nBcc: x@y.test", "Subject"},
		"subject":        {"FileMonk", "a@b.test", "c@d.test", inject},
	}

	for label, c := range cases {
		if _, err := buildMessage(c.name, c.from, c.to, "example.com", message{Subject: c.subject}); err == nil {
			t.Errorf("a line break in the %s was accepted — that is a header injection", label)
		}
	}
}

// TestBuildMessageProducesOneRecipient is the positive case, and checks the
// message has exactly the headers it should.
func TestBuildMessageProducesOneRecipient(t *testing.T) {
	msg, err := buildMessage("FileMonk", "noreply@example.com", "person@example.com", "example.com", message{Subject: "Hello", Heading: "Body text"})
	if err != nil {
		t.Fatalf("a legitimate message was refused: %v", err)
	}

	// Exactly one recipient header, not one plus whatever a value smuggled in.
	if n := strings.Count(msg, "To: "); n != 1 {
		t.Errorf("expected exactly 1 To header, found %d:\n%s", n, msg)
	}
	for _, want := range []string{"From: ", "To: <person@example.com>", "Subject: Hello", "Body text"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message is missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(strings.ToLower(msg), "bcc:") {
		t.Error("the message carries a Bcc header")
	}
}

// TestBuildMessageRejectsAnUnparseableRecipient stops a malformed address
// reaching the relay as a bare string.
func TestBuildMessageRejectsAnUnparseableRecipient(t *testing.T) {
	if _, err := buildMessage("FileMonk", "noreply@example.com", "not-an-address", "example.com", message{Subject: "Hi"}); err == nil {
		t.Error("an address with no @ was accepted")
	}
}

// TestMailCredentialsNeverPrintThePassword mirrors the storage-credential
// test: the relay password must not reach a log through a %v.
func TestMailCredentialsNeverPrintThePassword(t *testing.T) {
	const secret = "the-relay-password"
	c := MailCredentials{Password: secret}

	for _, format := range []string{"%v", "%s", "%+v", "%#v"} {
		if out := fmt.Sprintf(format, c); strings.Contains(out, secret) {
			t.Errorf("fmt %q leaked the relay password: %s", format, out)
		}
	}
	if wrapped := fmt.Errorf("relay refused %v", c); strings.Contains(wrapped.Error(), secret) {
		t.Errorf("error formatting leaked the relay password: %s", wrapped)
	}
}

func TestSMTPPasswordCanRebindOnlyToANewSender(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	keys, err := NewEncryptionKeyring(key, "")
	if err != nil {
		t.Fatalf("NewEncryptionKeyring: %v", err)
	}
	mail := &MailService{keys: keys}

	existing := &repository.SMTPConfig{
		Host: "relay.example.test", Port: 465, Username: "filemonk",
		FromAddress: "old@example.test", TLSMode: repository.TLSImplicit,
	}
	existing.Password, err = mail.Seal(existing, "relay-password")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	next := *existing
	next.FromAddress = "new@example.test"
	next.Password, err = mail.RebindPassword(existing, &next)
	if err != nil {
		t.Fatalf("sender-only rebind failed: %v", err)
	}
	if got, err := mail.password(&next); err != nil || got != "relay-password" {
		t.Fatalf("rebound password = %q, %v", got, err)
	}

	otherRelay := next
	otherRelay.Host = "attacker.example.test"
	if _, err := mail.RebindPassword(existing, &otherRelay); err == nil {
		t.Fatal("password was rebound to a different relay host")
	}
}
