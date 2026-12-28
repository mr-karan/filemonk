package agent

import (
	"strings"
	"testing"
)

func TestReadLines(t *testing.T) {
	const text = "one\ntwo\nthree\nfour"
	for name, tt := range map[string]struct {
		in                  string
		start, count, limit int
		want                lines
	}{
		"whole":          {text, 1, 0, 100, lines{text: text, end: 4, total: 4}},
		"empty":          {"", 1, 0, 100, lines{}},
		"final newline":  {"one\n", 1, 0, 100, lines{text: "one\n", end: 1, total: 1}},
		"middle":         {text, 2, 2, 100, lines{text: "two\nthree\n", end: 3, total: 4, next: 4}},
		"last":           {text, 4, 1, 100, lines{text: "four", end: 4, total: 4}},
		"past the end":   {text, 9, 0, 100, lines{total: 4}},
		"byte limit":     {text, 1, 0, 9, lines{text: "one\ntwo\n", end: 2, total: 4, next: 3}},
		"long line":      {"aaaaaaaa\nb\n", 1, 0, 4, lines{text: "aaaa", end: 1, total: 2, next: 2, cut: true}},
		"long last line": {"b\naaaaaaaa", 2, 0, 4, lines{text: "aaaa", end: 2, total: 2, cut: true}},
		"blank lines":    {"\n\nx", 1, 0, 100, lines{text: "\n\nx", end: 3, total: 3}},
	} {
		got, err := readLines(strings.NewReader(tt.in), tt.start, tt.count, tt.limit)
		if err != nil || got != tt.want {
			t.Errorf("%s: got %+v, %v\nwant %+v", name, got, err, tt.want)
		}
	}

	// A line longer than the read buffer is still one line.
	long := strings.Repeat("a", 200<<10)
	got, err := readLines(strings.NewReader(long+"\nend"), 2, 0, 100)
	if err != nil || got.text != "end" || got.total != 2 {
		t.Errorf("after a long line: %+v, %v", got, err)
	}
}

func TestClientNameIsSafeToRecord(t *testing.T) {
	if got := clientName(" Claude\x00\n Code\xff "); got != "Claude Code" {
		t.Errorf("got %q", got)
	}
	if got := clientName(strings.Repeat("é", 200)); got != strings.Repeat("é", maxClientName) {
		t.Errorf("a long name was cut to %d bytes", len(got))
	}
}
