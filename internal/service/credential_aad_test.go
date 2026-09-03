package service

import (
	"testing"

	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/repository"
)

func testLocation() repository.StorageLocation {
	return repository.StorageLocation{
		ID:         uuid.MustParse("6f1b5f3e-9c2a-4d7e-8b10-2f5a9c4e7d31"),
		Type:       model.StorageBackendS3,
		Endpoint:   "https://s3.example.com",
		Bucket:     "filemonk-primary",
		Root:       "prod/",
		Addressing: "path",

		// Deliberately set, and deliberately absent from the expected bytes:
		// both are mutable, so binding to them would invalidate the credential
		// on a routine edit.
		Name:           "Object storage",
		Region:         "ap-south-1",
		PublicEndpoint: "https://files.example.com",
	}
}

// TestCredentialAADIsStable pins the exact bytes a credential is sealed
// against.
//
// This is not a formatting test. The AAD is the additional authenticated data
// for AES-GCM: every credential already stored was sealed with these bytes, and
// AES-GCM authenticates them, so a single byte's difference means every stored
// credential fails to open. Not a wrong answer — a hard decryption failure, at
// the moment the server next tries to reach object storage.
//
// The literal below is therefore a compatibility contract with data already on
// disk, not a description of the current code. If a change here makes it fail,
// the change is wrong unless it ships with a migration that re-seals every
// credential under the new binding.
//
// It is easy to break by accident: reordering the identity table, marshalling
// from a map (Go sorts map keys), or renaming a field.
func TestCredentialAADIsStable(t *testing.T) {
	const want = `{"v":1,"id":"6f1b5f3e-9c2a-4d7e-8b10-2f5a9c4e7d31",` +
		`"type":"s3","endpoint":"https://s3.example.com","bucket":"filemonk-primary",` +
		`"root":"prod/","addressing":"path"}`

	if got := string(credentialAAD(testLocation())); got != want {
		t.Errorf("the credential binding changed, which orphans every stored credential.\n got: %s\nwant: %s", got, want)
	}
}

// TestCredentialAADEscapes checks the assembled JSON escapes exactly as
// encoding/json would, since the bytes are hand-assembled to control field
// order.
func TestCredentialAADEscapes(t *testing.T) {
	loc := testLocation()
	loc.Bucket = `we"ird/…bucket`

	const want = `{"v":1,"id":"6f1b5f3e-9c2a-4d7e-8b10-2f5a9c4e7d31",` +
		`"type":"s3","endpoint":"https://s3.example.com","bucket":"we\"ird/…bucket",` +
		`"root":"prod/","addressing":"path"}`

	if got := string(credentialAAD(loc)); got != want {
		t.Errorf("escaping differs from encoding/json.\n got: %s\nwant: %s", got, want)
	}
}

// TestIdentityTableDrivesEveryUse is the point of having one table: a field
// that binds a credential must also be a field the UI is told is frozen and a
// field Update refuses to change. Each of these was written out separately
// before, and a field present in one but not another is the failure mode.
func TestIdentityTableDrivesEveryUse(t *testing.T) {
	base := testLocation()

	for _, f := range identity {
		// Named to the UI as immutable.
		var named bool
		for _, n := range identityFields() {
			if n == f.Name {
				named = true
				break
			}
		}
		if !named {
			t.Errorf("%q binds the credential but is not reported as immutable", f.Name)
		}

		// Refused by Update once the location holds data. Mutating through the
		// table's own accessor is not possible, so each field is perturbed by
		// name against a copy.
		changed := base
		switch f.Name {
		case "type":
			changed.Type = model.StorageBackendLocal
		case "endpoint":
			changed.Endpoint = "https://other.example.com"
		case "bucket":
			changed.Bucket = "somewhere-else"
		case "root":
			changed.Root = "staging/"
		case "addressing":
			changed.Addressing = "virtual"
		default:
			t.Fatalf("identity gained the field %q with no case here — add one, "+
				"and confirm Update refuses it", f.Name)
		}

		if !identityChanged(base, changed) {
			t.Errorf("changing %q is not treated as changing the location's identity", f.Name)
		}

		if string(credentialAAD(base)) == string(credentialAAD(changed)) {
			t.Errorf("changing %q does not change the credential binding", f.Name)
		}
	}

	// The mutable fields must not bind, or a routine edit orphans the
	// credential.
	for name, mutate := range map[string]func(*repository.StorageLocation){
		"name":            func(l *repository.StorageLocation) { l.Name = "Renamed" },
		"region":          func(l *repository.StorageLocation) { l.Region = "eu-west-1" },
		"public_endpoint": func(l *repository.StorageLocation) { l.PublicEndpoint = "https://cdn.example.com" },
	} {
		changed := base
		mutate(&changed)

		if identityChanged(base, changed) {
			t.Errorf("%q is mutable but is treated as identity", name)
		}
		if string(credentialAAD(base)) != string(credentialAAD(changed)) {
			t.Errorf("%q is mutable but binds the credential, so editing it orphans the stored one", name)
		}
	}
}
