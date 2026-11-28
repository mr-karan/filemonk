package web

import (
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/listing"
	"github.com/mr-karan/filemonk/internal/service"
)

func TestFuncsIncludeUploadPolicy(t *testing.T) {
	renderer := &Renderer{}
	if _, ok := renderer.funcs()["UploadPolicy"].(func() service.UploadPolicy); !ok {
		t.Fatal("UploadPolicy template helper is missing or has the wrong type")
	}
}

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
