//go:build linux

package agent

import "testing"

// Boxes freeze below half of machine.disk_reserve and run again above the
// reserve; between the two they stay as they were (HUTCH-186).
func TestDiskFrozen(t *testing.T) {
	for _, tc := range []struct {
		name         string
		free, reserv float64
		frozen, want bool
	}{
		{"plenty", 40, 10, false, false},
		{"below reserve, above half", 7, 10, false, false},
		{"below half", 4.9, 10, false, true},
		{"empty", 0, 10, false, true},
		{"between, frozen stays frozen", 7, 10, true, true},
		{"at the reserve, thaws", 10, 10, true, false},
		{"above, thaws", 30, 10, true, false},
		{"reserve 0 never freezes", 0, 0, false, false},
		{"reserve 0 thaws", 0, 0, true, false},
	} {
		if got := diskFrozen(tc.free, tc.reserv, tc.frozen); got != tc.want {
			t.Errorf("%s: diskFrozen(%v, %v, %v) = %v, want %v", tc.name, tc.free, tc.reserv, tc.frozen, got, tc.want)
		}
	}
}
