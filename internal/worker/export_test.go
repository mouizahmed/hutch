//go:build linux

package worker

// FakeRuntime has w's boxes run without VMs, for tests from outside the package.
func (w *Worker) FakeRuntime() { w.fake = &forkOnly{guestRuntime{w: w}} }

// Clone is for tests from outside the package to skip without reflink.
var Clone = clone
