package server

import (
	"cmp"
	"strings"
)

type piProvider struct {
	name, protocol, baseURL, placeholder string
}

func (p *piProvider) modelID(model string) string {
	if p.protocol == "anthropic" {
		return cmp.Or(model, "claude-sonnet-4-6")
	}
	return cmp.Or(model, "gpt-4o-mini")
}

func (p providerLaunch) model(model string) string {
	if p.pi == nil {
		return model
	}
	// Qualify even slash-containing IDs, such as OpenRouter's openai/gpt-4o-mini.
	return p.pi.protocol + "/" + p.pi.modelID(model)
}

func (p providerLaunch) wrap(argv []string, model string, resume bool) []string {
	if p.pi == nil {
		return argv
	}
	model = p.pi.modelID(model)
	wireAPI := "openai-completions"
	if p.pi.protocol == "anthropic" {
		wireAPI = "anthropic-messages"
	}
	flags := []string{argv[0], "--provider", p.pi.protocol, "--api-key", p.pi.placeholder}
	if resume {
		flags = append(flags, "--model", p.model(model))
	}
	// Pi accepts thinking suffixes in --model. The gateway gets only the ID.
	id, suffix, _ := strings.Cut(model, ":")
	switch suffix {
	case "off", "minimal", "low", "medium", "high", "xhigh":
	default:
		id = model
	}
	return append(append([]string{"sh", "-ec", piProviderLaunch, "hutch-pi", p.pi.protocol, p.pi.baseURL, p.pi.placeholder, wireAPI, id, p.pi.name}, flags...), argv[1:]...)
}

// Pi takes its endpoint from models.json. Merge the selected entry as dev so
// existing providers, models, and per-model settings stay available. Give each
// named provider its own models.json view so another launch using the same wire
// protocol cannot change this Pi process's endpoint. Share the other Pi files.
const piProviderLaunch = `
dir=${PI_CODING_AGENT_DIR:-"$HOME/.pi/agent"}
dir=$(realpath -m "$dir")
launch_dir="$dir/.hutch-providers/$6"
mkdir -p "$launch_dir"
flock "$dir/.hutch-models.lock" node -e '
const fs = require("node:fs");
const {join} = require("node:path");
const [dir, launchDir, protocol, baseUrl, apiKey, api, id] = process.argv.slice(1);
const path = join(dir, "models.json");
let config = {};
try {
  config = JSON.parse(fs.readFileSync(path, "utf8"));
} catch (err) {
  if (err.code !== "ENOENT") throw err;
}
const providers = config.providers ??= {};
const provider = providers[protocol] ??= {};
Object.assign(provider, {baseUrl, apiKey});
const models = provider.models ??= [];
const model = models.find(model => model.id === id);
if (model) Object.assign(model, {baseUrl, api});
else models.push({id, baseUrl, api});
const data = JSON.stringify(config, null, 2) + "\n";
for (const target of [path, join(launchDir, "models.json")]) {
  const tmp = target + "." + process.pid;
  fs.writeFileSync(tmp, data, {mode: 0o600, flag: "wx"});
  try {
    fs.renameSync(tmp, target);
  } finally {
    fs.rmSync(tmp, {force: true});
  }
}
fs.mkdirSync(join(dir, "sessions"), {recursive: true});
for (const entry of fs.readdirSync(dir)) {
  if (entry === "models.json" || entry.startsWith(".hutch-")) continue;
  try {
    fs.symlinkSync(join(dir, entry), join(launchDir, entry));
  } catch (err) {
    if (err.code !== "EEXIST") throw err;
  }
}
' "$dir" "$launch_dir" "$1" "$2" "$3" "$4" "$5"
shift 6
PI_CODING_AGENT_DIR="$launch_dir" exec "$@"
`
