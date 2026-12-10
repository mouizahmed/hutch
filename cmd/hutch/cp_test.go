package main

import (
	"fmt"
	"testing"
)

func TestSplitBoxPath(t *testing.T) {
	for arg, want := range map[string]string{
		"misty-owl:data/a.bin": "misty-owl|data/a.bin|true",
		"misty-owl:":           "misty-owl||true",
		"./a:b":                "|./a:b|false",
		"/tmp/a:b":             "|/tmp/a:b|false",
		"data.bin":             "|data.bin|false",
		":x":                   "|:x|false",
	} {
		box, path, ok := splitBoxPath(arg)
		if got := fmt.Sprintf("%s|%s|%v", box, path, ok); got != want {
			t.Errorf("splitBoxPath(%q) = %s, want %s", arg, got, want)
		}
	}
}
