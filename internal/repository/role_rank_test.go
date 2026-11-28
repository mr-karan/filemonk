package repository

import (
	"os"
	"strings"
	"testing"
)

// TestShareQueriesUseNormalizedRoleRanking prevents the compatibility enum
// from becoming authoritative again. Rank orders labels for display only;
// permission checks union the normalized role permissions.
func TestShareQueriesUseNormalizedRoleRanking(t *testing.T) {
	query, err := os.ReadFile("../database/queries/share_grants.sql")
	if err != nil {
		t.Fatalf("read share grant query: %v", err)
	}
	sql := string(query)
	if strings.Contains(sql, "CASE sg.role") {
		t.Error("share queries rank the legacy enum instead of normalized roles")
	}
	if !strings.Contains(sql, "JOIN rbac_roles rr ON rr.id = sg.role_id") {
		t.Error("share queries do not resolve normalized role definitions")
	}
	if !strings.Contains(sql, "ORDER BY sg.resource_id, rr.rank DESC") {
		t.Error("share queries do not use role rank for presentation ordering")
	}

	access, err := os.ReadFile("../database/queries/rbac.sql")
	if err != nil {
		t.Fatalf("read effective access query: %v", err)
	}
	sql = string(access)
	if strings.Contains(sql, "CASE sg.role") {
		t.Error("effective access ranks the legacy enum instead of normalized roles")
	}
	if !strings.Contains(sql, "JOIN rbac_roles rr ON rr.id = shared.role_id") ||
		!strings.Contains(sql, "ORDER BY (shared.share_kind = 'folder') DESC, rr.rank DESC") {
		t.Error("effective access does not rank normalized share labels by folder and role rank")
	}
}
