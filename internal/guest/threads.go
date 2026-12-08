//go:build linux

package guest

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/mouizahmed/hutch/internal/guestproto"
)

// sep separates the fields of legacy tmux window lines; prompts and titles may hold "|".
const sep = "|~|"

// savedThreads is the box's agent threads as kept on its disk.
type savedThreads struct {
	Last    int                       `json:"last"`
	Threads []guestproto.ThreadStatus `json:"threads"`
}

var savedMu sync.Mutex
var savedLast []byte

// saveThreads writes the box's agent threads to its default disk path when they change.
func saveThreads(s savedThreads) {
	saveThreadsTo(guestproto.ThreadsPath, s)
}

func saveThreadsTo(path string, s savedThreads) {
	cleaned := savedThreads{Last: s.Last, Threads: make([]guestproto.ThreadStatus, len(s.Threads))}
	for i, t := range s.Threads {
		cleaned.Threads[i] = guestproto.ThreadStatus{
			N: t.N, Agent: t.Agent, Autonomy: t.Autonomy, Prompt: t.Prompt, Name: t.Name, Created: t.Created, Dir: t.Dir,
		}
	}
	data, _ := json.Marshal(cleaned)
	savedMu.Lock()
	defer savedMu.Unlock()
	if path == guestproto.ThreadsPath && bytes.Equal(data, savedLast) {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil && os.Rename(tmp, path) == nil {
		if path == guestproto.ThreadsPath {
			savedLast = data
		}
	}
}

func loadSavedThreads(path string) (savedThreads, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return savedThreads{}, false
	}
	var s savedThreads
	if json.Unmarshal(data, &s) != nil || len(s.Threads) == 0 {
		return savedThreads{}, false
	}
	return s, true
}

// restoreThreads reloads persisted agent threads into the native PTY manager on
// cold boot (marked dead so attaching automatically opens the agent's resume picker).
func restoreThreads() {
	defaultPTYManager.restoreFromDisk()
}
