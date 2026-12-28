package web

import (
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/listing"
)

func TestFileKindRecognizesCommonImageExtensions(t *testing.T) {
	for _, name := range []string{"icon.ico", "photo.heic", "scan.tif", "scan.tiff"} {
		t.Run(name, func(t *testing.T) {
			if got := listing.FileKind("application/octet-stream", name); got != "image" {
				t.Fatalf("FileKind(%q): got %q, want image", name, got)
			}
		})
	}
}

func TestSortDateIsComparableAsAString(t *testing.T) {
	// The table component sorts these as plain strings, so lexical order has
	// to match chronological order. If this ever stops holding, every date
	// column in the UI silently sorts wrong.
	earlier := time.Date(2026, 1, 5, 23, 59, 59, 0, time.UTC)
	later := time.Date(2026, 8, 31, 9, 0, 0, 0, time.UTC)

	if got := SortDate(earlier); got >= SortDate(later) {
		t.Fatalf("SortDate(%v) = %q should sort before SortDate(%v) = %q",
			earlier, got, later, SortDate(later))
	}
}

func TestSortDateNormalisesToUTC(t *testing.T) {
	// Two instants that are the same moment in different zones must produce
	// the same key, or a row's position would depend on the server's zone.
	ist := time.FixedZone("IST", 5*3600+1800)
	same := time.Date(2026, 8, 31, 14, 30, 0, 0, ist)
	utc := same.UTC()

	if SortDate(same) != SortDate(utc) {
		t.Fatalf("SortDate is zone-dependent: %q != %q", SortDate(same), SortDate(utc))
	}
}

func TestSortDateIsEmptyWhenAbsent(t *testing.T) {
	// "" is what the comparator treats as absent and pins to the bottom in
	// both directions, which is how "never signed in" stays below everyone
	// who has.
	for name, v := range map[string]any{
		"nil pointer": (*time.Time)(nil),
		"zero time":   time.Time{},
		"wrong type":  "not a time",
	} {
		if got := SortDate(v); got != "" {
			t.Errorf("SortDate(%s) = %q, want empty", name, got)
		}
	}
}

func TestCountAndPercent(t *testing.T) {
	for want, got := range map[string]string{
		"0":           Count(0),
		"999":         Count(999),
		"1,000":       Count(1000),
		"1 file":      Count(1, "file", "files"),
		"1,247 files": Count(1247, "file", "files"),
		"0%":          Percent(0),
		"<0.1%":       Percent(0.04),
		"1.5%":        Percent(1.52),
		"9%":          Percent(9),
		"10%":         Percent(9.96),
		"100%":        Percent(100),
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
