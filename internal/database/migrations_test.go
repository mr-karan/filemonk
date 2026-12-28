package database

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"testing"
)

// migrationHashes pins the SHA-256 of every migration. A migration that has
// shipped in a release has already run on other installs, and golang-migrate
// never runs it there again, so an edit leaves those databases with a schema a
// fresh install does not have.
var migrationHashes = map[string]string{
	"000001_init.down.sql":                            "933b02efbbdf941ed761fc474d2bc30de0bd6a4ec7b5f236223e5977960708c3",
	"000001_init.up.sql":                              "18f1619deeba0abda224fda3a6e1dbb5370da8a166fe690f0015b0ee5d333360",
	"000002_oidc_issuer.down.sql":                     "5054e544c6a4d8436e374e79e11fe69f906b61b226696774a889d084efc096cd",
	"000002_oidc_issuer.up.sql":                       "60085dead7a4f4debf98714e47e47e3b43bb93de2cfad0b912a63fdaa996102d",
	"000003_job_payload.down.sql":                     "fd14a3efea9bc8421f399f3f6df73de07d4b25d0b2ea45afe8b758040941afd4",
	"000003_job_payload.up.sql":                       "e40aef96fa582cdf1aa306a407c435d5c3aba3410f12ec2949291df0813a405e",
	"000004_personal_workspaces.down.sql":             "9b720895941f3676737cf633ccbf0b4986965d7e6aafa6b6e2c8d2b7ac7024f1",
	"000004_personal_workspaces.up.sql":               "3530eb3c9a3c9d90d7b69b88928b4d8aa060ed0db24e1542aa41a96a7bcf539a",
	"000005_storage_limits.up.sql":                    "ee5d6d0eeedc6c1775d5bb1e95884d20c0b05a928034a65f11eda5b0cab7f13e",
	"000005_storage_limits.down.sql":                  "87a3d3a552b909362192ddb29c66fae9f69b8571b1b740a07093df8454f4128d",
	"000006_signup_approval.up.sql":                   "e82fe4bfab45f126c80b6f2050aa1594ba0ca76caf4f24c72bafb35e4c6dfc42",
	"000006_signup_approval.down.sql":                 "ff37c31bda3d361c4604bf0ab5cfa1dc570b458ca4955e8aa06589a744b51076",
	"000007_email_notifications.down.sql":             "2f23d3a0a3371668d326e359cd97fd1576630f07ca2e472c33036cd48563d0a9",
	"000007_email_notifications.up.sql":               "161c53bdb04c4d97b0db587730db7e64fa2ab9ccec017c9678d9f4cffa407138",
	"000008_share_link_token_hash.down.sql":           "d6128f9f652536e1ced92c2900fc3d73134fc860180993acabb6bedc23206884",
	"000008_share_link_token_hash.up.sql":             "ba26a68d2b6b6e347b3675acb16196ff25c63d6a86d7894ba07b8b63bbef4e8b",
	"000009_refresh_token_replaced_by_index.down.sql": "3ad8c3bda58d4e55c71d19c325fd549e15b7e80e7b4f74bce495a9255ace724c",
	"000009_refresh_token_replaced_by_index.up.sql":   "289f44ffd9338634bf87f8c813f8b985de44990a328fd27c5a8e5ede9703eb52",
	"000010_webhooks.down.sql":                        "fdd201bafa753bbbada2586549baa7111d569e2e366e651be83b0cfdf7a358f1",
	"000010_webhooks.up.sql":                          "6fcf0c6d6c84f5f2ed26ae6094693eeaee4b97ce0f45970a07e7aa166d7e82a6",
	"000011_folder_watches.down.sql":                  "2353481297f52782c8376e554f3c4fcd290df872b58a52c3990ab584071d7d47",
	"000011_folder_watches.up.sql":                    "f56958888c9b9d8869f2c97899bcd19bcbaed85493edb9930e88ef2bf32fbec0",
	"000012_oauth.down.sql":                           "62cadad5362e19d7d2d97751aab2736c2734ee3bc0638d83dad02a7e41ac61b8",
	"000012_oauth.up.sql":                             "45028e238d96e8a301ecd61b89e918c9a7a8304ac0b184dcfd196533e79a081a",
}

func TestMigrationsArePairedNumberedAndPinned(t *testing.T) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}

	name := regexp.MustCompile(`^(\d{6})_[a-z0-9_]+\.(up|down)\.sql$`)
	directions := map[string][]string{}
	present := map[string]bool{}
	for _, entry := range entries {
		file := entry.Name()
		present[file] = true
		match := name.FindStringSubmatch(file)
		if match == nil {
			t.Errorf("%s: name a migration NNNNNN_description.up.sql or .down.sql", file)
			continue
		}
		directions[match[1]] = append(directions[match[1]], match[2])

		data, err := fs.ReadFile(migrationsFS, "migrations/"+file)
		if err != nil {
			t.Fatal(err)
		}
		digest := sha256.Sum256(data)
		sum := hex.EncodeToString(digest[:])
		switch pinned, ok := migrationHashes[file]; {
		case !ok:
			t.Errorf("%s is not pinned; add %q: %q to migrationHashes", file, file, sum)
		case pinned != sum:
			t.Errorf("%s has changed. If a release contains it, restore it and put the change in a new numbered pair. "+
				"Only for a migration no release contains, set its hash in migrationHashes to %q", file, sum)
		}
	}
	for file := range migrationHashes {
		if !present[file] {
			t.Errorf("%s is pinned but missing; a migration is never deleted or renamed", file)
		}
	}

	versions := make([]string, 0, len(directions))
	for version := range directions {
		versions = append(versions, version)
	}
	slices.Sort(versions)
	for i, version := range versions {
		if want := fmt.Sprintf("%06d", i+1); version != want {
			t.Errorf("migration %s breaks the sequence; the next number is %s", version, want)
		}
		found := directions[version]
		slices.Sort(found)
		if !slices.Equal(found, []string{"down", "up"}) {
			t.Errorf("migration %s needs exactly one .up.sql and one .down.sql, found %v", version, found)
		}
	}
}
