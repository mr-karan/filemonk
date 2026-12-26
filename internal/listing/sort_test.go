package listing

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"
)

func names(entries []Entry) []string {
	out := make([]string, len(entries))
	for i, entry := range entries {
		out[i] = entry.Name
	}
	return out
}

// table.test.js holds the browser to the same list, so a folder keeps its order
// when it grows past the size the browser sorts.
func TestSortOrdersNamesLikeTheBrowser(t *testing.T) {
	data, err := os.ReadFile("../../ui/src/js/testdata/name-order.json")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}

	var entries []Entry
	for _, name := range want {
		entries = append(entries, Entry{Name: name})
	}
	slices.Reverse(entries)
	Sort(entries, "name", false)
	if got := names(entries); !slices.Equal(got, want) {
		t.Errorf("order = %q, want %q", got, want)
	}
}

func TestSortKeepsFoldersFirstAndTiesInPlace(t *testing.T) {
	day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	entries := []Entry{
		{Name: "folder-a", IsFolder: true, Modified: day},
		{Name: "folder-b", IsFolder: true, Modified: day.Add(time.Hour)},
		{Name: "a", Size: 5, Modified: day},
		{Name: "b", Size: 9, Modified: day.Add(2 * time.Hour)},
		{Name: "c", Size: 5, Modified: day.Add(time.Hour)},
	}
	for _, tc := range []struct {
		key  string
		desc bool
		want []string
	}{
		{"name", true, []string{"folder-b", "folder-a", "c", "b", "a"}},
		{"size", false, []string{"folder-a", "folder-b", "a", "c", "b"}},
		{"size", true, []string{"folder-a", "folder-b", "b", "a", "c"}},
		{"modified", true, []string{"folder-b", "folder-a", "b", "c", "a"}},
	} {
		got := slices.Clone(entries)
		Sort(got, tc.key, tc.desc)
		if !slices.Equal(names(got), tc.want) {
			t.Errorf("%s desc=%t: %q, want %q", tc.key, tc.desc, names(got), tc.want)
		}
	}
}
