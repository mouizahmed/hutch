package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mouizahmed/hutch/internal/api"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

const (
	claudePluginRegistry      = "~/.claude/plugins/installed_plugins.json"
	claudeMarketplaceRegistry = "~/.claude/plugins/known_marketplaces.json"
)

func claudePluginRecord(file guestproto.File) bool {
	return file.Path == claudePluginRegistry || file.Path == claudeMarketplaceRegistry
}

type claudeMarketplace struct {
	Source string   `json:"source"`
	Repo   string   `json:"repo"`
	URL    string   `json:"url"`
	Path   string   `json:"path"`
	Ref    string   `json:"ref"`
	Sparse []string `json:"sparsePaths"`
}

func (m claudeMarketplace) installArgs() []string {
	var source string
	switch m.Source {
	case "github":
		source = m.Repo
	case "git", "url":
		source = m.URL
	case "directory", "file":
		if filepath.IsAbs(m.Path) {
			source = m.Path
		}
	}
	if source == "" || strings.HasPrefix(source, "-") {
		return nil
	}
	if m.Ref != "" {
		source += "#" + m.Ref
	}
	args := []string{"claude", "plugin", "marketplace", "add", source}
	if len(m.Sparse) > 0 {
		args = append(append(args, "--sparse"), m.Sparse...)
	}
	return args
}

// An environment or local install belongs to its original checkout. User-scoped
// installs can be recreated in the shared template.
func claudePluginInstalls(data []byte) ([]string, error) {
	type installation struct {
		Scope string `json:"scope"`
	}
	var registry struct {
		Plugins map[string]json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(data, &registry); err != nil {
		return nil, err
	}
	var plugins []string
	for id, raw := range registry.Plugins {
		var entries []installation
		if err := json.Unmarshal(raw, &entries); err != nil {
			var legacy installation
			if err := json.Unmarshal(raw, &legacy); err != nil {
				return nil, err
			}
			entries = []installation{legacy}
		}
		for _, entry := range entries {
			if entry.Scope == "" || entry.Scope == "user" {
				plugins = append(plugins, id)
				break
			}
		}
	}
	slices.Sort(plugins)
	return plugins, nil
}

// Recreate plugin files and records with Claude's CLI and the box's own home
// paths. Failed downloads never prevent a template from being built.
func (s *Server) restoreClaudePlugins(ctx context.Context, w *workerConn, box string, files []guestproto.File, stdout, stderr io.Writer) {
	warn := func(message string) {
		if stderr == io.Discard {
			log.Printf("warning: %s: %s", box, message)
		} else {
			fmt.Fprintln(stderr, "warning:", message)
		}
	}
	var installed, known []byte
	for _, f := range files {
		switch f.Path {
		case claudePluginRegistry:
			installed = f.Data
		case claudeMarketplaceRegistry:
			known = f.Data
		}
	}
	if len(installed) == 0 {
		return
	}
	plugins, err := claudePluginInstalls(installed)
	if err != nil {
		warn("cannot read the Claude plugin install registry")
		return
	}
	if len(plugins) == 0 {
		return
	}
	markets := map[string]struct {
		Source claudeMarketplace `json:"source"`
	}{}
	if len(known) > 0 && json.Unmarshal(known, &markets) != nil {
		warn("cannot read the Claude plugin marketplace registry")
		return
	}
	step(stdout, "restore Claude plugins")
	run := func(argv []string) bool {
		attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		// A private marketplace's CLI diagnostics can include its URL.
		return s.run(attempt, w, box, api.ExecParams{Argv: argv}, io.Discard, io.Discard) == nil
	}
	available := map[string]bool{}
	for _, plugin := range plugins {
		name, market, ok := strings.Cut(plugin, "@")
		if !ok || name == "" || market == "" || strings.HasPrefix(name, "-") {
			warn(fmt.Sprintf("skipping invalid Claude plugin id %q", plugin))
			continue
		}
		if market == "builtin" {
			continue
		}
		if _, tried := available[market]; !tried {
			source := markets[market].Source
			if source.Source == "" && market == "claude-plugins-official" {
				source = claudeMarketplace{Source: "github", Repo: "anthropics/claude-plugins-official"}
			}
			args := source.installArgs()
			available[market] = len(args) > 0 && run(args)
			if !available[market] {
				warn(fmt.Sprintf("could not add Claude marketplace %q", market))
			}
		}
		if !available[market] {
			continue
		}
		if !run([]string{"claude", "plugin", "install", "--scope", "user", plugin}) {
			warn(fmt.Sprintf("could not install Claude plugin %q", plugin))
		}
	}
}
