package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// A machine that doesn't answer the check-in is named (HUTCH-384).
func TestCheckInError(t *testing.T) {
	ctx, cancel := context.WithDeadline(t.Context(), time.Now())
	defer cancel()
	<-ctx.Done()
	for target, want := range map[string]string{"lab": "lab took more than 30 seconds", "": "this computer's hutchd took more than 30 seconds"} {
		if err := checkInError(ctx, target, ctx.Err()); !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "journalctl") {
			t.Errorf("%q: %v", target, err)
		}
	}
	other := errors.New("refused")
	if err := checkInError(t.Context(), "lab", other); !errors.Is(err, other) || err.Error() != "refused" {
		t.Errorf("an error that wasn't the time limit: %v", err)
	}
}
