package guestproto

import (
	"encoding/binary"
	"errors"
)

const (
	rawStdout = 'o'
	rawStderr = 'e'
	rawStdin  = 'i'
)

var errRawFrame = errors.New("malformed data frame")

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

func (in Input) RawFrame() (head, data []byte) {
	if in.Type != InputStdin {
		return nil, nil
	}
	return binary.BigEndian.AppendUint64([]byte{rawStdin}, uint64(in.Offset)), in.Data
}

func (in *Input) ParseFrame(b []byte) error {
	if len(b) < 9 || b[0] != rawStdin {
		return errRawFrame
	}
	*in = Input{Type: InputStdin, Offset: int64(binary.BigEndian.Uint64(b[1:9])), Data: b[9:]}
	return nil
}
