package worker

import (
	"os"
	"slices"
	"testing"

	"github.com/mouizahmed/hutch/internal/keys"
)

// A sleeping box's policy is saved for its next start; a nil allow leaves the
// box's as it is.
func TestSetNetworkAsleep(t *testing.T) {
	w := &Worker{Root: t.TempDir()}
	if err := os.MkdirAll(w.boxDir("a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.save(&Box{ID: "a", State: Asleep, Allow: []string{"10.0.0.5:5432"}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		egress  keys.EgressMode
		domains []string
		allow   []string
		want    []string
	}{
		{keys.EgressAllowlist, []string{"github.com"}, nil, []string{"10.0.0.5:5432"}},
		{keys.EgressDeny, nil, []string{"10.0.0.6:22"}, []string{"10.0.0.6:22"}},
		{keys.EgressDeny, nil, []string{}, nil},
	} {
		if _, err := w.SetNetwork("a", c.egress, c.domains, c.allow); err != nil {
			t.Fatal(err)
		}
		b, err := w.load("a")
		if err != nil {
			t.Fatal(err)
		}
		if b.Egress != c.egress || !slices.Equal(b.Domains, c.domains) || !slices.Equal(b.Allow, c.want) {
			t.Fatalf("after %s %v %v: %s %v %v", c.egress, c.domains, c.allow, b.Egress, b.Domains, b.Allow)
		}
	}
}
