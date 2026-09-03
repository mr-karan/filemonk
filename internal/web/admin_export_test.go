package web

import "testing"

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
