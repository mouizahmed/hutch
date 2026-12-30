package config

import (
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite docs/reference/settings.md from the schema")

const referencePath = "../../docs/reference/settings.md"

// The settings reference is generated from the schema, so the docs can't drift
// from it: go test ./internal/config -run TestSettingsReference -update
func TestSettingsReference(t *testing.T) {
	want := settingsReference()
	if *update {
		if err := os.WriteFile(referencePath, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(referencePath)
	if err != nil || string(got) != want {
		t.Fatalf("%s is out of date with the schema: go test ./internal/config -run TestSettingsReference -update", referencePath)
	}
}

var kindNames = map[Kind]string{String: "text", Bool: "true or false", Int: "whole number", Duration: "duration", Size: "size",
	Percent: "percentage", Enum: "one of", List: "list", Float: "number", Cron: "cron expression"}

// cliFlag is a flag like --agent in a setting's text, which Markdown would turn into a dash.
var cliFlag = regexp.MustCompile(`--[a-z][a-z-]*`)

func settingsReference() string {
	var b strings.Builder
	b.WriteString("---\ntitle: \"Settings reference\"\nsidebarTitle: \"Settings\"\ndescription: \"Each setting's default, and where you can set it.\"\n---\n\n")
	b.WriteString("Every setting Hutch reads, generated from its schema. See [configuration](../configuration.md) for the layers, and how to set them.\n\n")
	b.WriteString("Durations are like `30s`, `10m`, `8h`, or `30d`. Sizes are like `512M`, `8G`, or `1T`. **Layers** are where a setting can be set: `machine` (`hutch config set --machine`, or `--on <machine>`), `user` (your config), and `environment` (`hutch.toml` in its recipe). `hutch config explain` shows each setting's value for the current environment, and where it comes from.\n")
	groups := make([][]*Key, len(Sections))
	for _, k := range Keys {
		groups[k.Section()] = append(groups[k.Section()], k)
	}
	for i, g := range Sections {
		if len(groups[i]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n", g.Title)
		if g.Intro != "" {
			fmt.Fprintf(&b, "%s\n\n", g.Intro)
		}
		b.WriteString("| Setting | Default | Layers | |\n| --- | --- | --- | --- |\n")
		for _, k := range groups[i] {
			def := "none"
			if k.Default != nil {
				def = "`" + Display(k.Default) + "`"
			}
			layers := make([]string, len(k.Layers))
			for j, l := range k.Layers {
				layers[j] = l.String()
			}
			ls := strings.Join(layers, ", ")
			if k.Request {
				ls += " (a request)"
			}
			typ := kindNames[k.Kind]
			switch {
			case k.Kind == Enum:
				typ += " `" + strings.Join(k.Enum, "`, `") + "`"
			case k.Min != "" && k.Max != "":
				typ += ", " + k.Min + " to " + k.Max
			case k.Min != "":
				typ += ", at least " + k.Min
			}
			doc := cliFlag.ReplaceAllString(strings.ReplaceAll(k.Doc, "|", `\|`), "`$0`")
			fmt.Fprintf(&b, "| `%s` | %s | %s | %s. *%s.* |\n", k.Path, def, ls, upperFirst(doc), typ)
		}
	}
	return b.String()
}

// upperFirst starts a sentence, leaving words like vCPUs as they are.
func upperFirst(s string) string {
	if len(s) < 2 || strings.ToLower(s[1:2]) != s[1:2] {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
