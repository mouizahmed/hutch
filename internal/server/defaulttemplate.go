package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/durable"
	"github.com/mouizahmed/hutch/internal/rpc"
	"github.com/mouizahmed/hutch/internal/version"
)

// A box that isn't from an environment starts from its machine's default template:
// the base image with every agent installed, asleep, so a new box is a warm
// fork with everything there. Like an environment template it holds no logins or
// config of its own; each fork gets the user layer. It's rebuilt when hutchd,
// the agents or user-setup.sh change, and a fork doesn't depend on it after.

// defaultTemplateSize is 2 vCPU and 4 GB, the size environment templates have
// by default, or on a machine too small for that, the biggest smaller size
// that fits. (size.cpu and size.memory are environment settings; a box without a
// environment has none.) Its memory snapshot takes that much disk.
func (s *Server) defaultTemplateSize() need {
	sizes := []need{{memMiB: 4096, vcpus: 2}, {memMiB: 2048, vcpus: 2}, {memMiB: 1024, vcpus: 1}}
	for _, n := range sizes {
		if s.checkFits(n, "") == nil {
			return n
		}
	}
	return sizes[0]
}

// What the steps of making a box that print nothing may take; those that print
// are limited by stepStall.
var bootLimit = 5 * time.Minute

// saveLimit is how long saving a box of memMiB may take: its memory written at
// 20 MiB/s, and five minutes more.
func saveLimit(memMiB int) time.Duration {
	return 5*time.Minute + time.Duration(memMiB)*time.Second/20
}

const defaultTemplatePrefix = "hutch-default-"

func defaultTemplateID(w *workerConn) string {
	return defaultTemplatePrefix + strings.TrimPrefix(w.id, "w-")
}

// isDefaultTemplate reports whether b, as its machine has it, is a default
// template: by where it's stored, or before it is, by its name.
func isDefaultTemplate(b api.Box) bool {
	return strings.HasPrefix(b.Environment, durable.SharedPrefix) || b.UID == "" && strings.HasPrefix(b.ID, defaultTemplatePrefix)
}

// defaultTemplateKey changes whenever the template would come out different:
// a new hutchd (whose upgrade may bring a new base image), the agents to
// install, user-setup.sh, or the default box size.
func (s *Server) defaultTemplateKey() (string, error) {
	agents, err := s.agentSetKey()
	if err != nil {
		return "", err
	}
	n := s.defaultTemplateSize()
	sum := sha256.Sum256([]byte(strings.Join([]string{version.String(), agents, fmt.Sprintf("%d/%d", n.vcpus, n.memMiB)}, "\x01")))
	return "default:" + hex.EncodeToString(sum[:8]), nil
}

// agentSetKey changes whenever installAgents would install something else: the
// agents to install, their install and model list commands, Claude plugin
// records, or user-setup.sh.
func (s *Server) agentSetKey(toml ...[]byte) (string, error) {
	set := s.adapters()
	l, _, err := s.userLayer()
	if err != nil {
		return "", err
	}
	install, _ := s.agentsToInstall(set, toml...)
	parts := make([]string, 0, len(install))
	for _, a := range install {
		parts = append(parts, fmt.Sprintf("%s\x00%s\x00%s\x00%t", a.Name, a.Install, a.ListModels, a.RestoreClaudePlugins))
		if a.RestoreClaudePlugins {
			for _, f := range l.Files[a.Name] {
				if claudePluginRecord(f) {
					parts = append(parts, fmt.Sprintf("%s\x00%x", f.Path, sha256.Sum256(f.Data)))
				}
			}
		}
	}
	sort.Strings(parts)
	sum := sha256.Sum256([]byte(strings.Join(append([]string{l.UserSetup}, parts...), "\x01")))
	return hex.EncodeToString(sum[:8]), nil
}

// removeWithin is removeBox for a caller that waits no longer than limit for the
// box itself.
func (s *Server) removeWithin(ctx context.Context, id string, limit time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	return s.removeBox(ctx, id)
}

// ensureDefaultTemplate returns w's default template, building it first when
// there's none or it's out of date. Building takes a minute or two, as an
// operation that everyone who needs the template follows: a caller that leaves
// doesn't end it for the others.
func (s *Server) ensureDefaultTemplate(ctx context.Context, w *workerConn, out io.Writer) (string, error) {
	// Twice: what was built meanwhile may be out of date already.
	for range 2 {
		op, err := s.startDefaultTemplate(w)
		if err != nil {
			return "", fmt.Errorf("default template: %w", err)
		}
		if op == nil {
			break
		}
		msg := fmt.Sprintf("Waiting for this machine's default template to be built (operation %s).", op.info.ID)
		fmt.Fprintln(out, msg)
		s.setWaiting(ctx, msg)
		err = op.follow(ctx, func(c opChunk) error {
			_, err := out.Write(c.Data)
			return err
		})
		s.setWaiting(ctx, "")
		if err != nil {
			return "", err
		}
		if _, err := op.outcome(); err != nil {
			return "", fmt.Errorf("default template: %w (hutch operations %s --log)", err, op.info.ID)
		}
	}
	return defaultTemplateID(w), nil
}

// startDefaultTemplate returns the build of w's default template under way,
// starting one when the template is missing or out of date, and nil when it's
// ready.
func (s *Server) startDefaultTemplate(w *workerConn) (*operation, error) {
	s.defaultMu.Lock()
	defer s.defaultMu.Unlock()
	if op := s.defaultBuilds[w.id]; op != nil && op.snapshot().State == api.OperationRunning {
		return op, nil
	}
	id := defaultTemplateID(w)
	key, err := s.defaultTemplateKey()
	if err != nil {
		return nil, err
	}
	old, oldErr := s.store.box(id)
	if oldErr == nil {
		if m, err := s.store.meta(id); err == nil && m.commits[api.RootPath] == key && old.State == api.BoxAsleep {
			return nil, nil
		}
	}
	op, err := s.startOp(api.OpDefaultTemplate, id, func(ctx context.Context, out *rpc.Out) (any, error) {
		stdout, _ := out.Writers()
		if oldErr == nil {
			step(stdout, "rebuild the default template")
			if err := s.removeWithin(ctx, id, bootLimit); err != nil {
				return nil, fmt.Errorf("replace the default template: %w", err)
			}
		} else {
			step(stdout, "build the default template (once; later boxes start from it)")
		}
		err := s.buildDefaultTemplate(ctx, w, id, key, stdout)
		if err != nil {
			s.removeWithin(context.WithoutCancel(ctx), id, time.Minute)
		}
		return nil, err
	})
	if err != nil {
		return nil, err
	}
	s.defaultBuilds[w.id] = op
	return op, nil
}

func (s *Server) buildDefaultTemplate(ctx context.Context, w *workerConn, id, key string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	disk := int64(0)
	if cfg, err := s.settings(); err == nil {
		disk = cfg.Size("disk.size")
	}
	n := s.defaultTemplateSize()
	uid := "b-" + randomHex(8)
	_, _, err := s.makeBox(ctx, &newBox{
		row:        defaultTemplateBuild,
		ForkParams: api.ForkParams{ID: id, Idle: api.Idle{Timeout: time.Hour}, Worker: w.id, VCPUs: n.vcpus, MemMiB: n.memMiB},
		image:      api.DefaultImage, diskBytes: disk,
		meta: boxMeta{kind: api.BoxDefault, uid: uid},
		then: func(ctx context.Context, w *workerConn, _ api.Box) error {
			// It's never been given a login: forks may be granted any.
			if err := s.store.setBoxCredentials(id, []string{}); err != nil {
				return err
			}
			if err := s.installAgents(ctx, w, id, nil, out, out); err != nil {
				return err
			}
			s.recordAgentModels(ctx, w, id, out)
			step(out, "save the default template")
			for _, script := range []string{stopLeftovers, "sync; echo 3 > /proc/sys/vm/drop_caches"} {
				// Best done, not needed: a failure only makes the template bigger.
				bounded(ctx, time.Minute, out, out, func(ctx context.Context, _, _ io.Writer) error {
					return s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", script}}, io.Discard, io.Discard)
				})
			}
			if err := bounded(ctx, saveLimit(n.memMiB), out, out, func(ctx context.Context, _, _ io.Writer) error {
				_, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: id})
				return err
			}); err != nil {
				return fmt.Errorf("save it: %w", err)
			}
			// Only now, asleep for good: what's in it now is what boxes made from
			// it may share. It has had no login and none of your files but what
			// every box gets from it, and nothing wakes it again.
			store := s.templateStore(uid)
			s.hostEnvironment(ctx, w, store.Environment)
			s.environmentRecord(ctx, store.Environment)
			if _, err := s.callForBox(ctx, w, api.BoxSetStore, api.SetStoreParams{ID: id, Store: *store}); err != nil {
				return fmt.Errorf("store it: %w", err)
			}
			// Last, so a half-built one is never taken for ready.
			return s.store.putMeta(id, boxMeta{kind: api.BoxDefault, commits: map[string]string{api.RootPath: key}})
		},
	}, out, out)
	return err
}

// warmDefaultTemplate rebuilds a machine's default template in the
// background when it connects, if it has one that an upgrade made out of date,
// so the next box doesn't wait. A machine that never made one (one only used
// for environments, or CI's) doesn't start now: the first box asking builds it.
func (s *Server) warmDefaultTemplate(w *workerConn) {
	if b, err := s.store.box(defaultTemplateID(w)); err != nil || b.Kind != api.BoxDefault {
		return
	}
	// The operation logs how it ends.
	if _, err := s.startDefaultTemplate(w); err != nil {
		log.Printf("worker %s: default template: %v", w.id, err)
	}
}
