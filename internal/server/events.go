package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/wire"
)

// hub sends clients what changed: after any write or report the server lists
// boxes and workers again and sends the differences from the last list.
type hub struct {
	kick      chan struct{}
	refreshMu sync.Mutex

	mu              sync.Mutex
	boxes           map[string]api.Box // with their threads
	boxEnvironments map[string]string  // last known environment per box ID (for EventBoxRemoved)
	workers         map[string]api.Worker
	subs            map[chan api.Event]bool
	dirty           bool
	// usage is each box's usage as last sent, and when: a busy box's usage goes
	// out at most every api.UsageEvery, its latest on the first list after that.
	usage map[string]sentUsage
}

type sentUsage struct {
	usage []api.BoxUsage
	at    time.Time
}

func newHub() *hub {
	return &hub{kick: make(chan struct{}, 1), boxes: map[string]api.Box{}, boxEnvironments: map[string]string{}, workers: map[string]api.Worker{},
		subs: map[chan api.Event]bool{}, dirty: true, usage: map[string]sentUsage{}}
}

// changed asks for a new list; changes made while one is taken are folded into
// the next.
func (s *Server) changed() {
	select {
	case s.events.kick <- struct{}{}:
	default:
	}
}

func (s *Server) refreshEvents() error {
	s.events.refreshMu.Lock()
	defer s.events.refreshMu.Unlock()

	ctx := context.Background()
	boxes, err := s.boxList(ctx, nil, nil)
	if err != nil {
		return err
	}
	workers, err := s.workerList(ctx, nil, nil)
	if err != nil {
		return err
	}
	list := boxes.([]api.Box)
	for i := range list {
		list[i] = s.enrichBox(list[i]) // as GET /v1/boxes has it
	}
	s.events.update(list, workers.([]api.Worker))
	return nil
}

func (s *Server) publish() {
	for range s.events.kick {
		if !s.events.hasSubscribersOrMarkDirty() {
			continue
		}
		_ = s.refreshEvents()
	}
}

func (h *hub) hasSubscribersOrMarkDirty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.subs) == 0 {
		h.dirty = true
		return false
	}
	return true
}

func (h *hub) isDirty() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dirty
}

func (h *hub) update(boxes []api.Box, workers []api.Worker) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []api.Event
	next := make(map[string]api.Box, len(boxes))
	for _, b := range boxes {
		next[b.ID] = b
		h.boxEnvironments[b.ID] = b.Environment
		old, had := h.boxes[b.ID]
		if !had || !boxEqual(old, b) {
			bb := withoutThreads(b)
			out = append(out, api.Event{Type: api.EventBox, Box: &bb})
		}
		if len(old.Threads) > 0 || len(b.Threads) > 0 {
			if !had || !slices.EqualFunc(old.Threads, b.Threads, threadEqual) {
				was := make(map[int]api.Thread, len(old.Threads))
				for _, t := range old.Threads {
					was[t.N] = t
				}
				for _, t := range b.Threads {
					if prev, ok := was[t.N]; !ok || !threadEqual(prev, t) {
						out = append(out, api.Event{Type: api.EventThread, Thread: &t})
					}
					delete(was, t.N)
				}
				for n := range was {
					out = append(out, api.Event{Type: api.EventThreadRemoved, ID: b.ID, N: n})
				}
			}
		}
	}
	now := time.Now()
	for _, b := range boxes {
		sent := h.usage[b.ID]
		if !slices.EqualFunc(sent.usage, b.Usage, usageEqual) && now.Sub(sent.at) >= api.UsageEvery {
			out = append(out, api.Event{Type: api.EventUsage, ID: b.ID, Usage: b.Usage})
			h.usage[b.ID] = sentUsage{b.Usage, now}
		}
	}
	for id := range h.boxes {
		if _, ok := next[id]; !ok {
			out = append(out, api.Event{Type: api.EventBoxRemoved, ID: id})
			delete(h.usage, id)
		}
	}
	nextWorkers := make(map[string]api.Worker, len(workers))
	for _, w := range workers {
		nextWorkers[w.ID] = w
		if old, had := h.workers[w.ID]; !had || !workerEqual(old, w) {
			out = append(out, api.Event{Type: api.EventWorker, Worker: &w})
		}
	}
	for id := range h.workers {
		if _, ok := nextWorkers[id]; !ok {
			out = append(out, api.Event{Type: api.EventWorkerRemoved, ID: id})
		}
	}
	h.boxes, h.workers, h.dirty = next, nextWorkers, false
	for ch := range h.subs {
		for _, e := range out {
			select {
			case ch <- e:
			default:
				// Too far behind: it ends, and reconnects to a fresh start.
				close(ch)
				delete(h.subs, ch)
			}
			if !h.subs[ch] {
				break
			}
		}
	}
}

// send gives every client one event that isn't part of the state.
func (h *hub) send(e api.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- e:
		default:
			close(ch)
			delete(h.subs, ch)
		}
	}
}

// subscribe returns a channel of changes, and the current state as events to
// send first.
func (h *hub) subscribe() (chan api.Event, []api.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var start []api.Event
	for _, w := range h.workers {
		start = append(start, api.Event{Type: api.EventWorker, Worker: &w})
	}
	for _, b := range h.boxes {
		bb := withoutThreads(b)
		start = append(start, api.Event{Type: api.EventBox, Box: &bb})
		for _, t := range b.Threads {
			start = append(start, api.Event{Type: api.EventThread, Thread: &t})
		}
	}
	start = append(start, api.Event{Type: api.EventSynced})
	ch := make(chan api.Event, 4096)
	h.subs[ch] = true
	return ch, start
}

// box is a box as the hub last listed it, with its threads.
func (h *hub) box(id string) (api.Box, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	b, ok := h.boxes[id]
	return b, ok
}

func (h *hub) unsubscribe(ch chan api.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs[ch] {
		close(ch)
		delete(h.subs, ch)
	}
}

func (s *Server) eventStream(ctx context.Context, _ json.RawMessage, conn net.Conn) error {
	if s.events.isDirty() {
		_ = s.refreshEvents()
	}
	ch, start := s.events.subscribe()
	defer s.events.unsubscribe(ch)
	start = append(s.runningOpEvents(), start...)
	if s.events.isDirty() {
		s.changed()
	}
	for _, e := range start {
		if err := wire.Write(conn, e); err != nil {
			return nil
		}
	}
	defer func() { _ = conn.SetReadDeadline(time.Now()) }()
	gone := make(chan struct{})
	go func() {
		var b [1]byte
		conn.Read(b[:])
		close(gone)
	}()
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return fmt.Errorf("events: fell behind")
			}
			if err := wire.Write(conn, e); err != nil {
				return nil
			}
		case <-gone:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// runningOpEvents are the running operations as events, for a stream to start with.
func (s *Server) runningOpEvents() []api.Event {
	ops, err := s.listOps(false, "")
	if err != nil {
		return nil
	}
	events := make([]api.Event, len(ops))
	for i := range ops {
		events[i] = api.Event{Type: api.EventOperation, Operation: &ops[i]}
	}
	return events
}

func withoutThreads(b api.Box) api.Box {
	b.Threads = nil
	return b
}

func (h *hub) boxEnvironment(id string) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if b, ok := h.boxes[id]; ok {
		return b.Environment, true
	}
	p, ok := h.boxEnvironments[id]
	return p, ok
}

func boxEqual(a, b api.Box) bool {
	return a.ID == b.ID &&
		a.Worker == b.Worker &&
		a.Machine == b.Machine &&
		a.State == b.State &&
		a.Creating == b.Creating &&
		slices.Equal(a.Warnings, b.Warnings) &&
		a.Image == b.Image &&
		a.VCPUs == b.VCPUs &&
		a.MemMiB == b.MemMiB &&
		a.Generation == b.Generation &&
		a.Uploaded == b.Uploaded &&
		a.Class == b.Class &&
		a.ReachIP == b.ReachIP &&
		a.Created.Equal(b.Created) &&
		a.Environment == b.Environment &&
		a.Kind == b.Kind &&
		a.Branch == b.Branch &&
		a.Base == b.Base &&
		a.Changes == b.Changes &&
		a.Unpushed == b.Unpushed &&
		a.Added == b.Added &&
		a.Removed == b.Removed &&
		a.Path == b.Path &&
		a.UID == b.UID &&
		a.Owner == b.Owner &&
		a.Egress == b.Egress &&
		a.Inbound == b.Inbound &&
		slices.Equal(a.Domains, b.Domains)
}

func usageEqual(a, b api.BoxUsage) bool {
	return a.Login == b.Login && a.Requests == b.Requests && a.Errors == b.Errors &&
		a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens
}

func threadEqual(a, b api.Thread) bool {
	return a.Box == b.Box &&
		a.N == b.N &&
		a.Agent == b.Agent &&
		a.Autonomy == b.Autonomy &&
		a.Title == b.Title &&
		a.Created.Equal(b.Created) &&
		a.State == b.State &&
		a.Unread == b.Unread
}

func workerEqual(a, b api.Worker) bool {
	return a.ID == b.ID &&
		a.Name == b.Name &&
		a.Class == b.Class &&
		a.Version == b.Version &&
		a.Online == b.Online &&
		a.LastSeen.Equal(b.LastSeen) &&
		a.CPUs == b.CPUs &&
		a.MemMiB == b.MemMiB &&
		a.Arch == b.Arch &&
		slices.Equal(a.Classes, b.Classes) &&
		a.Disk == b.Disk &&
		slices.EqualFunc(a.Boxes, b.Boxes, func(x, y api.Box) bool {
			return boxEqual(x, y) && slices.EqualFunc(x.Threads, y.Threads, threadEqual)
		}) &&
		a.ReservedMiB == b.ReservedMiB &&
		a.UsedMiB == b.UsedMiB &&
		a.Gone == b.Gone &&
		a.Draining == b.Draining &&
		a.Lead == b.Lead &&
		a.Link == b.Link &&
		a.SSH == b.SSH &&
		a.NoBoxes == b.NoBoxes &&
		loadEqual(a.Load, b.Load) &&
		pressureEqual(a.MemPressure, b.MemPressure)
}

func loadEqual(a, b *api.LoadAvg) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func pressureEqual(a, b *api.MemoryPressure) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
