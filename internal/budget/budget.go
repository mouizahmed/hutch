// Package budget holds what Hutch may weigh and cost; tests check against it.
package budget

import "testing"

// Each is what it was when last raised, rounded up by about 1%; small counts
// are exact, so that one more is refused.
var budgets = map[string]int{
	"go_lines":            84_600,
	"go_comment_lines":    6_025,
	"direct_dependencies": 18,
	"hutchd_bytes":        43_740_000,
	"hutch_bytes":         13_000_000,
	"hutch_guest_bytes":   8_010_000,
	"console_bytes":       1_767_000,

	// What the lead's database costs, on the server tests' fake machine.
	"create_commits": 26, "create_db_bytes": 216_500, "create_syncs": 6,
	"save_commits": 2, "save_db_bytes": 16_700, "save_syncs": 1,
	"wake_commits": 2, "wake_db_bytes": 16_700, "wake_syncs": 1,
	"copy_commits": 11, "copy_db_bytes": 96_000, "copy_syncs": 3,

	"save_bucket_requests": 3,
}

// Check fails t when got is over the budget called name.
func Check(t testing.TB, name string, got int) {
	t.Helper()
	max, ok := budgets[name]
	t.Logf("%s: %d of %d", name, got, max)
	if !ok || got > max {
		t.Errorf("%s is %d, over its budget of %d: if it should be, raise it in internal/budget/budget.go in this pull request", name, got, max)
	}
}
