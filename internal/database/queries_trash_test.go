package database

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestSoftDeletedRowsAreFilteredOut makes the trash's central invariant
// checkable instead of remembered.
//
// A trashed file or folder keeps its row. Every query that answers "what is in
// this project" therefore has to say deleted_at IS NULL, and one that forgets
// does not fail — it quietly lists something the user deleted, in one surface
// and not the others, which reads as the delete having half worked. That is a
// bug nobody sees until someone reports that a deleted file "came back" on one
// page.
//
// The predicate is written out at roughly thirty query sites, which is the
// right call — a files_live view would pin its column list at creation and have
// to be recreated by every migration that adds a column, and RLS would need a
// per-connection setting threaded through a pooled connection. Explicit is
// better here. But explicit only works if something checks, so this reads the
// sqlc query files and fails on any read or write against files or folders
// that neither carries the predicate nor is marked trash-exempt with a reason.
func TestSoftDeletedRowsAreFilteredOut(t *testing.T) {
	for _, name := range []string{"files.sql", "folders.sql"} {
		path := filepath.Join("queries", name)

		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("could not read %s: %v", path, err)
		}

		for _, q := range splitNamedQueries(string(body)) {
			// An INSERT cannot select a trashed row, so it has nothing to filter.
			if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(stripComments(q.sql))), "INSERT") {
				continue
			}

			if strings.Contains(q.comments, "trash-exempt:") {
				continue
			}

			if !strings.Contains(q.sql, "deleted_at IS NULL") {
				t.Errorf("%s: query %q reads or writes rows without deleted_at IS NULL, "+
					"so it would include trashed ones.\n"+
					"Add the predicate, or if it is meant to see trashed rows, say so with a "+
					"comment line beginning \"-- trash-exempt:\" and the reason.",
					path, q.name)
			}
		}
	}
}

// namedQuery is one `-- name: X :kind` block: its leading comments and its SQL.
type namedQuery struct {
	name     string
	comments string
	sql      string
}

var queryNameRe = regexp.MustCompile(`(?m)^--\s*name:\s*(\w+)\s*:\w+[^\n]*\n`)

func splitNamedQueries(body string) []namedQuery {
	locs := queryNameRe.FindAllStringSubmatchIndex(body, -1)

	out := make([]namedQuery, 0, len(locs))
	for i, loc := range locs {
		end := len(body)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}

		block := body[loc[1]:end]

		var comments, sql strings.Builder
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "--") {
				comments.WriteString(line)
				comments.WriteString("\n")
				continue
			}
			sql.WriteString(line)
			sql.WriteString("\n")
		}

		out = append(out, namedQuery{
			name:     body[loc[2]:loc[3]],
			comments: comments.String(),
			sql:      sql.String(),
		})
	}

	return out
}

func stripComments(sql string) string {
	var b strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}
