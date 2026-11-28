package web

import (
	"slices"
	"testing"
)

func TestCSVCellEscapesSpreadsheetFormulas(t *testing.T) {
	for _, value := range []string{"=SUM(A1:A2)", "+1", "-1", "@cmd"} {
		if got := csvCell(value); got != "'"+value {
			t.Errorf("csvCell(%q) = %q, want apostrophe-prefixed value", value, got)
		}
	}
	if got := csvCell("ordinary"); got != "ordinary" {
		t.Errorf("csvCell(ordinary) = %q", got)
	}
}

func TestAdminAuditFilterListsEmittedFamilies(t *testing.T) {
	want := []string{"file", "folder", "member", "project", "role", "settings", "share", "storage", "user"}
	got := slices.Clone(auditActions)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("audit families = %v, want %v", got, want)
	}
}
