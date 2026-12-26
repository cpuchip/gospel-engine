package db

import (
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestMigrationNumbersConsecutive ensures embedded SQL migrations form a strict
// 1..N sequence with no gaps and no duplicate version numbers. Migrate skips
// already-recorded version numbers silently, so a duplicate or gap can skip a
// real migration in production.
func TestMigrationNumbersConsecutive(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read migrations dir: %v", err)
	}
	seen := map[int]string{}
	var versions []int
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(e.Name(), "_", 2)
		if len(parts) != 2 {
			t.Fatalf("migration %q does not follow NNN_name.sql", e.Name())
		}
		v, err := strconv.Atoi(parts[0])
		if err != nil || v <= 0 {
			t.Fatalf("migration %q has invalid version prefix %q", e.Name(), parts[0])
		}
		if prev, dup := seen[v]; dup {
			t.Fatalf("duplicate migration version %d: %q and %q", v, prev, e.Name())
		}
		seen[v] = e.Name()
		versions = append(versions, v)
	}
	if len(versions) == 0 {
		t.Fatal("no migrations found")
	}
	sort.Ints(versions)
	for i, v := range versions {
		want := i + 1
		if v != want {
			t.Fatalf("migration sequence gap or offset: got %v, expected 1..%d", versions, len(versions))
		}
	}
}
