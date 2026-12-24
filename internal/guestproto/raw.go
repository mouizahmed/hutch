package guestproto

import (
	"encoding/binary"
	"errors"
)

// Output and input travel as raw frames (wire.Write): one byte says what they
// are, and input's offset follows it.
const (
	rawStdout = 'o'
	rawStderr = 'e'
	rawStdin  = 'i'
)

var errRawFrame = errors.New("malformed data frame")

// RawFrame makes output a raw frame.
func (r Response) RawFrame() (head, data []byte) {
	switch r.Type {
	case RespStdout:
		return []byte{rawStdout}, r.Data
	case RespStderr:
		return []byte{rawStderr}, r.Data
	case RespHello, RespOK, RespError, RespExit, RespStatus, RespThread:
	}
	return nil, nil
}

// ParseFrame reads output's raw frame.
func (r *Response) ParseFrame(b []byte) error {
	if len(b) == 0 || b[0] != rawStdout && b[0] != rawStderr {
		return errRawFrame
	}
	*r = Response{Type: RespStdout, Data: b[1:]}
	if b[0] == rawStderr {
		r.Type = RespStderr
	}
	return nil
}

// RawFrame makes input a raw frame.
func (in Input) RawFrame() (head, data []byte) {
	if in.Type != InputStdin {
		return nil, nil
	}
	return binary.BigEndian.AppendUint64([]byte{rawStdin}, uint64(in.Offset)), in.Data
}

// ParseFrame reads input's raw frame.
func (in *Input) ParseFrame(b []byte) error {
	if len(b) < 9 || b[0] != rawStdin {
		return errRawFrame
	}
	*in = Input{Type: InputStdin, Offset: int64(binary.BigEndian.Uint64(b[1:9])), Data: b[9:]}
	return nil
}
