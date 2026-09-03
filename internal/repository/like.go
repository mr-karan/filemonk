package repository

import "strings"

// likeEscaper neutralises the LIKE metacharacters, using Postgres's default
// backslash escape. Without this, searching for "100%" matches every row and
// a name like "report_1" also matches "report-1".
var likeEscaper = strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)

// escapeLike prepares user input for use inside a LIKE pattern.
func escapeLike(s string) string {
	return likeEscaper.Replace(s)
}
