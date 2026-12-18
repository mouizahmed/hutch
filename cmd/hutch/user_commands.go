package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/mouizahmed/hutch/internal/agents"
	"github.com/mouizahmed/hutch/internal/guestproto"
)

func configCommandPaths(f guestproto.File, selectors []string, home string) ([]string, []string, error) {
	doc, err := agents.DecodeConfig(f.Path, f.Data)
	if err != nil {
		return nil, nil, err
	}
	var paths, warnings []string
	expansion := expand.Config{Env: expand.ListEnviron("HOME=" + home)}
	for _, selector := range selectors {
		for _, command := range selectedConfigCommands(doc, strings.Split(selector, ".")) {
			tree, err := syntax.NewParser().Parse(strings.NewReader(command), "")
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("%s: cannot parse a command under %s to find local paths", f.Path, selector))
				continue
			}
			syntax.Walk(tree, func(node syntax.Node) bool {
				word, ok := node.(*syntax.Word)
				if !ok {
					return true
				}
				if !literalCommandWord(word.Parts) {
					return true
				}
				value, err := expand.Literal(&expansion, word)
				if err == nil {
					if suffix, ok := strings.CutPrefix(value, "~/"); ok {
						value = filepath.Join(home, filepath.FromSlash(suffix))
					}
					if filepath.IsAbs(value) {
						rel, err := filepath.Rel(home, value)
						if err == nil && filepath.IsLocal(rel) && rel != "." {
							paths = append(paths, "~/"+filepath.ToSlash(rel))
						}
					}
				}
				return false
			})
		}
	}
	return paths, warnings, nil
}

func selectedConfigCommands(value any, keys []string) []string {
	if len(keys) == 0 {
		if cmd, ok := value.(string); ok {
			return []string{cmd}
		}
		return nil
	}
	if keys[0] != "*" {
		object, _ := value.(map[string]any)
		return selectedConfigCommands(object[keys[0]], keys[1:])
	}
	var out []string
	switch value := value.(type) {
	case map[string]any:
		for _, item := range value {
			out = append(out, selectedConfigCommands(item, keys[1:])...)
		}
	case []any:
		for _, item := range value {
			out = append(out, selectedConfigCommands(item, keys[1:])...)
		}
	}
	return out
}

// Only literal words and simple HOME references are eligible. In particular,
// sync never evaluates command substitutions or expands globs.
func literalCommandWord(parts []syntax.WordPart) bool {
	for _, part := range parts {
		switch p := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			if !literalCommandWord(p.Parts) {
				return false
			}
		case *syntax.ParamExp:
			if p.Param.Value != "HOME" || p.Excl || p.Length || p.Width || p.Index != nil ||
				p.Slice != nil || p.Repl != nil || p.Names != 0 || p.Exp != nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}
