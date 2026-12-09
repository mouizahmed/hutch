package guestproto

import (
	"fmt"
	"testing"

	"github.com/mouizahmed/hutch/internal/rpc"
)

func TestResponseErrKeepsKind(t *testing.T) {
	err := Response{Type: RespError, Error: "thread 1 exited", Code: rpc.ThreadExited}.Err()
	if rpc.KindOf(fmt.Errorf("guest: %w", err)) != rpc.ThreadExited || err.Error() != "thread 1 exited" {
		t.Fatalf("got %v, kind %q", err, rpc.KindOf(err))
	}
	if rpc.KindOf(Response{Type: RespError, Error: "old guest"}.Err()) != "" {
		t.Fatal("an error with no code has no kind")
	}
}
