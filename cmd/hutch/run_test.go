package main

import "testing"

// Agent text printed in human mode can't carry escape sequences to the
// operator's terminal (audit 2026-12-09 S10).
func TestTermSafe(t *testing.T) {
	in := "ok\x1b]52;c;ZXZpbA==\x07 \x1b[31mred\x1b[0m\r\nnext\tcol\x08"
	if got := termSafe(in); got != "ok red\nnext\tcol" {
		t.Fatalf("termSafe = %q", got)
	}
}
