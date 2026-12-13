package main

import "testing"

func TestShareURL(t *testing.T) {
	name := func() string { return "lead.example" }
	for in, want := range map[string]string{
		"http://0.0.0.0:7421/_hutch_share?key=hs_1":       "http://lead.example:7421/_hutch_share?key=hs_1",
		"http://[::]:7421/_hutch_share?key=hs_1":          "http://lead.example:7421/_hutch_share?key=hs_1",
		"http://100.64.0.1:7421/_hutch_share?key=hs_1":    "http://100.64.0.1:7421/_hutch_share?key=hs_1",
		"http://127.0.0.1:7421/_hutch_share?key=hs_1":     "http://127.0.0.1:7421/_hutch_share?key=hs_1",
		"http://box.tailnet.ts.net:7421/_hutch_share?k=1": "http://box.tailnet.ts.net:7421/_hutch_share?k=1",
	} {
		if got := shareURL(in, name); got != want {
			t.Errorf("shareURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := shareURL("http://0.0.0.0:7421/x", func() string { return "" }); got != "http://0.0.0.0:7421/x" {
		t.Errorf("with no machine name: %q", got)
	}
}
