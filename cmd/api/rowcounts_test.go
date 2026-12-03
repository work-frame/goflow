package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// migratedTables is every table the migrations create, plus
// schema_migrations, which the migrator itself creates.
func migratedTables(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("../../internal/database/migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	re := regexp.MustCompile(`(?im)^\s*CREATE TABLE\s+(?:IF NOT EXISTS\s+)?(\w+)`)
	tables := []string{"schema_migrations"}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			tables = append(tables, m[1])
		}
	}
	slices.Sort(tables)
	return slices.Compact(tables)
}

// The row counts a restore prints are what a person compares with
// production. A table missing from them is a table nobody checks: after
// migration 14, api_keys was restored and its structure checked, but its
// rows were never counted (found by the December 2026 drill; Task 90).
// Every table the migrations create must be counted by the drill, the
// recovery and count-rows.sh. Case 77 breaks this one.
func TestRowCountsCoverEveryTable(t *testing.T) {
	parallelTest(t)
	want := migratedTables(t)
	if !slices.Contains(want, "api_keys") || !slices.Contains(want, "jobs") {
		t.Fatalf("the migration scan found %v; it should find jobs and api_keys", want)
	}

	loop := regexp.MustCompile(`(?m)^for t in ([a-z_ ]+); do\n\s+printf '  %-18s %s\\n' "\$t"`)
	for _, script := range []string{"scripts/restore-drill.sh", "scripts/recover.sh"} {
		m := loop.FindAllStringSubmatch(readRepoFile(t, script), -1)
		if len(m) != 1 {
			t.Errorf("%s: found %d row-count loops, want 1", script, len(m))
			continue
		}
		got := strings.Fields(m[0][1])
		for _, table := range want {
			if !slices.Contains(got, table) {
				t.Errorf("%s doesn't count the rows of %s", script, table)
			}
		}
	}

	countRows := readRepoFile(t, "scripts/count-rows.sh")
	for _, table := range want {
		if !regexp.MustCompile(`SELECT '` + table + `', count\(\*\) FROM ` + table + `\b`).MatchString(countRows) {
			t.Errorf("scripts/count-rows.sh doesn't count the rows of %s", table)
		}
	}
}
