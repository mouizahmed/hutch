//go:build linux

package worker

func (w *Worker) FakeRuntime() { w.fake = &forkOnly{guestRuntime{w: w}} }

var Clone = clone
