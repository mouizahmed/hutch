package server

import (
	"bytes"
	"testing"
	"testing/synctest"
	"time"
)

func TestStepTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		times := timeSteps(&out)
		step(times, "image")
		time.Sleep(90 * time.Second)
		step(times, "checkout")
		time.Sleep(100 * time.Millisecond)
		step(times, "verify.sh")
		time.Sleep(4 * time.Minute)
		out.Reset()
		times.print()
		if want := "\nTook 5m30s\n   1m30s  image\n    4m0s  verify.sh\n"; out.String() != want {
			t.Errorf("got %q, want %q", out.String(), want)
		}
	})
}
