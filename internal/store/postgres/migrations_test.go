// SPDX-License-Identifier: Apache-2.0

package postgres

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

var (
	// takesAway matches the statements by which a migration would take from
	// the store what the release before it reads or writes: see migrationsFS.
	takesAway = regexp.MustCompile(`(?i)\bdrop\s+(table|column|constraint)\b|\brename\b|\balter\s+column\b`)
	// addColumn starts each column a statement adds. The release before
	// inserts rows without it, so a NOT NULL column needs a default.
	addColumn = regexp.MustCompile(`(?i)\badd\s+column\b`)
	notNull   = regexp.MustCompile(`(?i)\bnot\s+null\b`)
	byDefault = regexp.MustCompile(`(?i)\bdefault\b`)
)

// additiveProblem is the first statement of sql that does not only add, or ""
// when there is none.
func additiveProblem(sql string) string {
	for _, statement := range strings.Split(sql, ";") {
		var code []string
		for _, line := range strings.Split(statement, "\n") {
			if text, _, _ := strings.Cut(line, "--"); strings.TrimSpace(text) != "" {
				code = append(code, strings.TrimSpace(text))
			}
		}
		text := strings.Join(code, " ")
		if takesAway.MatchString(text) {
			return text
		}
		for _, column := range addColumn.Split(text, -1)[1:] {
			if notNull.MatchString(column) && !byDefault.MatchString(column) {
				return text
			}
		}
	}
	return ""
}

// Every migration only adds, so the release before it keeps working on the
// store during a rolling upgrade.
func TestMigrationsOnlyAdd(t *testing.T) {
	names, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		t.Fatalf("migrations: %v, %d files", err, len(names))
	}
	for _, name := range names {
		sql, err := fs.ReadFile(migrationsFS, name)
		if err != nil {
			t.Fatal(err)
		}
		if problem := additiveProblem(string(sql)); problem != "" {
			t.Errorf("%s does not only add: %s", name, problem)
		}
	}
	for sql, additive := range map[string]bool{
		"ALTER TABLE incidents DROP COLUMN vendor;":                         false,
		"ALTER TABLE incidents RENAME COLUMN vendor TO accelerator_vendor;": false,
		"ALTER TABLE incidents ALTER COLUMN vendor TYPE INTEGER;":           false,
		"DROP TABLE nodes;": false,
		"ALTER TABLE incidents DROP CONSTRAINT incidents_pkey;":                                         false,
		"ALTER TABLE incidents ADD COLUMN kept INTEGER NOT NULL;":                                       false,
		"ALTER TABLE incidents ADD COLUMN a INTEGER NOT NULL DEFAULT 0, ADD COLUMN b INTEGER NOT NULL;": false,
		"ALTER TABLE incidents ADD COLUMN kept INTEGER NOT NULL DEFAULT 0;":                             true,
		"ALTER TABLE incidents ADD COLUMN note TEXT;":                                                   true,
		"CREATE INDEX IF NOT EXISTS idx_kept ON incidents (kept);":                                      true,
		"-- a comment may say drop column\nALTER TABLE incidents ADD COLUMN note TEXT;":                 true,
	} {
		if got := additiveProblem(sql) == ""; got != additive {
			t.Errorf("%q: additive %v, want %v", sql, got, additive)
		}
	}
}
