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
	if !strings.Contains(sql, "ORDER BY rr.rank DESC") {
		t.Error("share queries do not use role rank for presentation ordering")
	}
}
