package service

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestStorageCredentialsNeverPrintTheSecret checks the one thing standing
// between a storage secret and the log file.
//
// StorageCredentials carries a live secret access key. Anything that formats a
// struct — a %v in an error, a slog attribute, a debug print added while
// chasing something else — would otherwise write it out in full, and logs are
// exactly the thing that gets copied into tickets and pasted into chat.
//
// The String and LogValue methods are only ever reached through fmt.Stringer
// and slog.LogValuer, so nothing calls them by name and a dead-code sweep
// reports them as unreachable. This test is what makes them provably load
// bearing.
func TestStorageCredentialsNeverPrintTheSecret(t *testing.T) {
	const secret = "wJalrXUtnFEMI-K7MDENG-bPxRfiCYEXAMPLEKEY"

	creds := StorageCredentials{
		AccessKeyID:     "AKIAIOSFODNN7EXAMPLE",
		SecretAccessKey: secret,
	}

	for _, format := range []string{"%v", "%s", "%+v", "%#v"} {
		rendered := fmt.Sprintf(format, creds)
		if strings.Contains(rendered, secret) {
			t.Errorf("fmt %q leaked the secret access key: %s", format, rendered)
		}
	}

	// Through a real logger, the way it would actually escape.
	var out bytes.Buffer
	slog.New(slog.NewTextHandler(&out, nil)).
		Info("configured storage", "credentials", creds)

	if strings.Contains(out.String(), secret) {
		t.Errorf("slog leaked the secret access key: %s", out.String())
	}

	// Inside an error, which is how most values reach a log by accident.
	if wrapped := fmt.Errorf("failed to reach the store with %v", creds); strings.Contains(wrapped.Error(), secret) {
		t.Errorf("error formatting leaked the secret access key: %s", wrapped)
	}
}
