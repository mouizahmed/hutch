package names

import (
	"strings"
	"testing"
)

func TestFit(t *testing.T) {
	long := strings.Repeat("a", Max)
	for _, got := range []string{Fit(long, "-returned", Max), Fit(long, "-fork-1a2b", Max)} {
		if len(got) != Max || !Valid(got) {
			t.Errorf("Fit gave %q (%d bytes)", got, len(got))
		}
	}
	if got := Fit("app", "-returned", Max); got != "app-returned" {
		t.Errorf("Fit(app) = %q", got)
	}
	if Valid(long+"a") || Valid("-a") || Valid("A") || !Valid("a-") {
		t.Error("Valid disagrees with the rule")
	}
}
