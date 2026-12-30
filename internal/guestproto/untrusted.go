package guestproto

import (
	"io"
	"strings"
	"unicode"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/wire"
)

// Root in a box answers for its guest, so what it says is bounded and made
// printable here, before the machine keeps or shows any of it.
const (
	maxReplyJSON = 1 << 20
	maxThreads   = 256
	maxPorts     = 4096
	maxText      = 1 << 10
	maxPath      = 4 << 10
	// The last second that a time.Time can be encoded as JSON.
	maxUnix = 253402214400
)

// ReadReply reads one answer of a box's guest.
func ReadReply(r io.Reader, resp *Response) error { return wire.ReadJSONMax(r, resp, maxReplyJSON) }

func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "")
	}
	return s
}

func cleanTime(sec int64) int64 {
	if sec < 0 || sec > maxUnix {
		return 0
	}
	return sec
}

func (t *ThreadStatus) clean() {
	t.Agent, t.Name = clean(t.Agent, maxText), clean(t.Name, maxText)
	t.Prompt, t.Title = clean(t.Prompt, maxText), clean(t.Title, maxText)
	t.Autonomy = agents.Autonomy(clean(string(t.Autonomy), maxText))
	t.Dir = clean(t.Dir, maxPath)
	t.LastOutput, t.LastInput = cleanTime(t.LastOutput), cleanTime(t.LastInput)
	t.BellAt, t.Created = cleanTime(t.BellAt), cleanTime(t.Created)
}

func (s *Status) clean() {
	s.Threads = s.Threads[:min(len(s.Threads), maxThreads)]
	for i := range s.Threads {
		s.Threads[i].clean()
	}
	s.Ports = s.Ports[:min(len(s.Ports), maxPorts)]
	if s.Git != nil {
		s.Git.Branch = clean(s.Git.Branch, maxText)
	}
}
