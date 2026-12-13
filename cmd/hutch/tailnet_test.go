package main

import (
	"strings"
	"testing"
)

func TestReadAuthKey(t *testing.T) {
	if k, err := readAuthKey(" tskey-a ", strings.NewReader("ignored")); err != nil || k != "tskey-a" {
		t.Fatalf("flag = %q, %v", k, err)
	}
	if k, err := readAuthKey("-", strings.NewReader("tskey-b\nmore\n")); err != nil || k != "tskey-b" {
		t.Fatalf("stdin = %q, %v", k, err)
	}
	if k, err := readAuthKey("-", strings.NewReader("tskey-c")); err != nil || k != "tskey-c" {
		t.Fatalf("stdin without newline = %q, %v", k, err)
	}
	if _, err := readAuthKey("-", strings.NewReader("\n")); err == nil {
		t.Fatal("empty stdin: want an error")
	}
}
