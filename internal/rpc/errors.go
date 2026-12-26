package rpc

import (
	"errors"
	"fmt"
)

// Kind classifies an error for whoever answers it: the HTTP API picks its
// status and code by it. An error with no Kind is the server's fault.
type Kind string

const (
	NotFound Kind = "not_found"
	Conflict Kind = "conflict"
	Invalid  Kind = "invalid"
	// Forbidden: the API token may not do this.
	Forbidden Kind = "forbidden"
	// ThreadExited: a terminal whose program exited was asked for input.
	ThreadExited Kind = "thread_exited"
	// NotAnAgent: an agent-only operation on a terminal that runs a command.
	NotAnAgent Kind = "not_an_agent"
	// Unavailable: hutchd is stopping and takes no new long operations; try again shortly.
	Unavailable Kind = "unavailable"
	// Unreachable: a repository refused Hutch for want of a login, or the box's
	// network keeps it from being fetched.
	Unreachable Kind = "repository_unreachable"
)

// Error is an error of a Kind. The kind crosses an RPC with the message.
type Error struct {
	Kind Kind
	err  error
}

func (e *Error) Error() string { return e.err.Error() }
func (e *Error) Unwrap() error { return e.err }

// Errorf is fmt.Errorf (wrapping included) with a Kind.
func Errorf(kind Kind, format string, a ...any) error {
	return &Error{Kind: kind, err: fmt.Errorf(format, a...)}
}

// KindOf is err's Kind, or empty.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return ""
}

// errorFrame is the frame that carries err.
func errorFrame(err error) Frame {
	return Frame{Type: FrameError, Error: err.Error(), Code: KindOf(err)}
}

// Err is the error a received error frame carries.
func (f Frame) Err() error {
	err := errors.New(f.Error)
	if f.Code != "" {
		err = &Error{Kind: f.Code, err: err}
	}
	return answer{err}
}

// answer is an error the other side sent.
type answer struct{ error }

func (a answer) Unwrap() error { return a.error }

// Answered reports whether err came from the other side, so the call reached it
// and failed there, and not from a connection lost or a caller that gave up.
func Answered(err error) bool {
	var a answer
	return errors.As(err, &a)
}
