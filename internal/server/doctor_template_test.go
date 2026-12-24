package server

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mouizahmed/hutch/internal/api"
)

func TestFingerprintComparison(t *testing.T) {
	for _, data := range []string{"", "null", "{}", `{"working files":"short"}`} {
		if _, err := decodeFingerprint([]byte(data)); err == nil {
			t.Fatalf("invalid fingerprint accepted: %q", data)
		}
	}
	first, err := decodeFingerprint([]byte(`{"working files":"` + strings.Repeat("a", 64) + `","tool node":"before"}`))
	if err != nil {
		t.Fatal(err)
	}
	next, err := decodeFingerprint([]byte(`{"tool node":"before","working files":"` + strings.Repeat("a", 64) + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	if changes := changedFingerprints(first, next); len(changes) != 0 {
		t.Fatalf("JSON order changed fingerprint: %v", changes)
	}
	next["tool node"] = "after"
	next["tool go"] = "new"
	delete(next, "working files")
	want := []string{"tool go", "tool node", "working files"}
	if got := changedFingerprints(first, next); !reflect.DeepEqual(got, want) {
		t.Fatalf("changes=%v; want %v", got, want)
	}
}

// Doctor builds once, in a box it removes, and compares two builds only when asked.
func TestTemplateDoctorBuildsOnceUnlessAsked(t *testing.T) {
	v := newRepoVM(t, "app")
	v.environment("app", map[string]string{".": "app"})
	doctor := func(body any) string {
		t.Helper()
		var out opDoneHTTPResponse
		if err := json.Unmarshal(v.call(http.MethodPost, "/v1/environments/app/doctor", body, http.StatusOK), &out); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, c := range out.Checks.Checks {
			got = append(got, c.Name+" "+c.Status)
		}
		boxes, err := v.s.store.boxes()
		if err != nil || slices.ContainsFunc(boxes, func(b api.Box) bool { return strings.HasPrefix(b.ID, "doctor-") }) {
			t.Fatalf("boxes left: %v, %v", boxes, err)
		}
		return strings.Join(got, ", ")
	}
	if got := doctor(map[string]any{}); got != "verification warn, build ok" || v.fingerprints != 0 {
		t.Fatalf("one build: %s, %d fingerprints", got, v.fingerprints)
	}
	if got := doctor(map[string]any{"twice": true}); got != "verification warn, build 1 of 2 ok, reproducibility fail, build 2 of 2 ok" || v.fingerprints != 2 {
		t.Fatalf("two builds: %s, %d fingerprints", got, v.fingerprints)
	}
}
