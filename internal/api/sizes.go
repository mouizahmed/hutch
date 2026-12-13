package api

import "slices"

// BoxSize is a box's CPU count and memory reservation or cap.
type BoxSize struct {
	CPU    int `json:"cpu"`
	MemMiB int `json:"mem_mib"`
}

// BoxSizes lists the built-in sizes plus the configured size, if distinct.
func BoxSizes(current BoxSize) []BoxSize {
	sizes := []BoxSize{{2, 4096}, {4, 8192}, {8, 16384}, {16, 32768}}
	if current != (BoxSize{}) && !slices.Contains(sizes, current) {
		sizes = append(sizes, current)
	}
	return sizes
}

// SizeFit reports how many additional boxes of one size fit on each machine.
type SizeFit struct {
	CPU     int            `json:"cpu"`
	Memory  string         `json:"memory" doc:"Memory size as displayed by hutch sizes"`
	Current bool           `json:"current,omitempty" doc:"The configured size"`
	Fits    map[string]int `json:"fits" doc:"Estimated additional boxes by machine name, excluding offline machines"`
	Caps    []string       `json:"caps,omitempty" doc:"gVisor machines, where memory sizes are caps"`
}

// CountFits estimates how many additional boxes fit at their full size.
// An empty gVisor machine can take one box capped at its RAM rounded up to a GB.
func (sz BoxSize) CountFits(cpus, memMiB, reservedMiB int, margin float64, gvisor bool) int {
	if sz.CPU > cpus {
		return 0
	}
	count := max(0, int(float64(memMiB)*(1-margin))-reservedMiB) / sz.MemMiB
	if gvisor && reservedMiB == 0 && sz.MemMiB <= (memMiB+1023)/1024*1024 {
		return max(1, count)
	}
	return count
}
