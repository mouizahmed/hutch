package agent

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mouizahmed/hutch/internal/api"
)

func parseLoadAvg(text string) (api.LoadAvg, error) {
	fields := strings.Fields(text)
	if len(fields) < 3 {
		return api.LoadAvg{}, fmt.Errorf("loadavg: expected at least 3 fields, got %d", len(fields))
	}
	var vals [3]float64
	for i := range 3 {
		v, err := strconv.ParseFloat(fields[i], 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return api.LoadAvg{}, fmt.Errorf("loadavg: invalid field %q", fields[i])
		}
		vals[i] = v
	}
	return api.LoadAvg{Load1: vals[0], Load5: vals[1], Load15: vals[2]}, nil
}

func parseMemoryPressure(text string) (api.MemoryPressure, bool) {
	var mp api.MemoryPressure
	var seenSome, seenFull bool
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		var avg10 float64
		var found bool
		for _, f := range fields[1:] {
			raw, ok := strings.CutPrefix(f, "avg10=")
			if !ok {
				continue
			}
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				break
			}
			avg10, found = v, true
			break
		}
		if !found {
			continue
		}
		switch fields[0] {
		case "some":
			mp.SomeAvg10 = avg10
			seenSome = true
		case "full":
			mp.FullAvg10 = avg10
			seenFull = true
		}
	}
	if !seenSome && !seenFull {
		return api.MemoryPressure{}, false
	}
	return mp, true
}
