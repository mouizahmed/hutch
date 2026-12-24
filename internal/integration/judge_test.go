//go:build runtime && linux

package integration

// Every check is a cell with a name. A cell on the known-bugs list must fail,
// and any other must pass.

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
)

type judge struct {
	suite   string
	backend string
	mu      sync.Mutex
	seen    map[string]string // cell to "pass", "FAIL" or its ticket
	skipped map[string]bool   // ways left to another shard, or not asked for
}

func (s *suite) judge(name string) *judge {
	return &judge{suite: name, backend: os.Getenv("HUTCH_TEST_BACKEND"), seen: map[string]string{}}
}

func errorf(format string, args ...any) error { return fmt.Errorf(format, args...) }

func envList(name string) []string {
	if v := os.Getenv(name); v != "" {
		return strings.Split(v, ",")
	}
	return nil
}

// report judges one cell: err is what is wrong with it, nil when nothing is.
func (j *judge) report(t *testing.T, cell string, err error) {
	t.Helper()
	cell = j.suite + "/" + cell
	ticket := ticketFor(cell, j.backend)
	j.mu.Lock()
	defer j.mu.Unlock()
	switch {
	case err != nil && ticket != "":
		j.seen[cell] = ticket
		t.Logf("XFAIL %s (%s): %v", cell, ticket, err)
	case err != nil:
		j.seen[cell] = "FAIL"
		t.Errorf("FAIL %s: %v", cell, err)
	case ticket != "":
		j.seen[cell] = "FAIL"
		t.Errorf("XPASS %s passes now: remove it from the %s entry in knownbugs_test.go", cell, ticket)
	case j.seen[cell] == "":
		j.seen[cell] = "pass"
	}
}

// finish logs the cells, and fails for a listed one that never ran.
func (j *judge) finish(t *testing.T) {
	t.Helper()
	var cells []string
	for c := range j.seen {
		cells = append(cells, c)
	}
	slices.Sort(cells)
	for _, c := range cells {
		t.Logf("CELL %s %s %s", j.backend, c, j.seen[c])
	}
	if t.Failed() {
		return
	}
	var missing []error
	for _, c := range listedCells(j.backend) {
		// A way that can't make its box has none of its other cells.
		way, _, _ := strings.Cut(c, "@")
		way = way[:strings.LastIndex(way, "/")]
		if strings.HasPrefix(c, j.suite+"/") && !j.skipped[strings.TrimPrefix(way, j.suite+"/")] && j.seen[c] == "" && j.seen[way+"/create@made"] == "" {
			missing = append(missing, errorf("%s", c))
		}
	}
	if len(missing) > 0 {
		t.Errorf("listed as known bugs but never checked:\n%v", errors.Join(missing...))
	}
}
