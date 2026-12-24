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

// defaultTemplateLocks keeps two callers from building one machine's default
// template at once.
var defaultTemplateLocks keyedMutex // worker id

func defaultTemplateID(w *workerConn) string {
	return "hutch-default-" + strings.TrimPrefix(w.id, "w-")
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

// ensureDefaultTemplate returns w's default template, building it first when
// there's none or it's out of date. Building takes a minute or two.
func (s *Server) ensureDefaultTemplate(ctx context.Context, w *workerConn, out io.Writer) (string, error) {
	defer defaultTemplateLocks.lock(w.id)()

	id := defaultTemplateID(w)
	key, err := s.defaultTemplateKey()
	if err != nil {
		return "", err
	}
	if b, err := s.store.box(id); err == nil {
		if m, err := s.store.meta(id); err == nil && m.commits[api.RootPath] == key && b.State == api.BoxAsleep {
			return id, nil
		}
		step(out, "rebuild the default template")
		if err := s.removeBox(ctx, id); err != nil {
			return "", fmt.Errorf("replace the default template: %w", err)
		}
	} else {
		step(out, "build the default template (once; later boxes start from it)")
	}
	if err := s.buildDefaultTemplate(ctx, w, id, key, out); err != nil {
		rm, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		s.removeBox(rm, id)
		return "", fmt.Errorf("default template: %w", err)
	}
	return id, nil
}

func (s *Server) buildDefaultTemplate(ctx context.Context, w *workerConn, id, key string, out io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	disk := int64(0)
	if cfg, err := s.settings(); err == nil {
		disk = cfg.Size("disk.size")
	}
	n := s.defaultTemplateSize()
	_, _, err := s.makeBox(ctx, &newBox{
		row:        defaultTemplateBuild,
		ForkParams: api.ForkParams{ID: id, Idle: api.Idle{Timeout: time.Hour}, Worker: w.id, VCPUs: n.vcpus, MemMiB: n.memMiB},
		image:      api.DefaultImage, diskBytes: disk,
		meta: boxMeta{kind: api.BoxDefault, commits: map[string]string{api.RootPath: key}},
		then: func(ctx context.Context, w *workerConn, _ api.Box) error {
			// It's never been given a login: forks may be granted any.
			if err := s.store.setBoxCredentials(id, []string{}); err != nil {
				return err
			}
			if err := s.installAgents(ctx, w, id, nil, out, out); err != nil {
				return err
			}
			s.recordAgentModels(ctx, w, id, out)
			s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", stopLeftovers}}, io.Discard, io.Discard)
			s.run(ctx, w, id, api.ExecParams{User: "root", Argv: []string{"sh", "-c", "sync; echo 3 > /proc/sys/vm/drop_caches"}}, io.Discard, io.Discard)
			_, err := s.callForBox(ctx, w, api.BoxSleep, api.IDParams{ID: id})
			return err
		},
	}, out, out)
	return err
}

// warmDefaultTemplate rebuilds a machine's default template in the
// background when it connects, if it has one that an upgrade made out of date,
// so the next box doesn't wait. A machine that never made one (one only used
// for environments, or CI's) doesn't start now: the first box asking builds it.
func (s *Server) warmDefaultTemplate(ctx context.Context, w *workerConn) {
	if b, err := s.store.box(defaultTemplateID(w)); err != nil || b.Kind != api.BoxDefault {
		return
	}
	if _, err := s.ensureDefaultTemplate(ctx, w, io.Discard); err != nil && ctx.Err() == nil {
		log.Printf("worker %s: %v", w.id, err)
	}
}
