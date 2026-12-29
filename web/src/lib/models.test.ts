import assert from "node:assert/strict";
import { test } from "node:test";
import type { AgentInfo, ModelList, Provider } from "./api.ts";
import { agentModels, keptEffort, modelEfforts, agentProviders } from "./models.ts";

const provider = (name: string, extra: Partial<Provider>): Provider => ({ name, key_set: false, sign_ins: [], agents: [], default_for: [], ...extra });

test("an agent's providers are those it can use, the ones with a credential first", () => {
  const providers = [
    provider("deepseek", { label: "DeepSeek", agents: [{ name: "claude", native: false }] }),
    provider("anthropic", {
      label: "Anthropic",
      sign_ins: [{ agents: ["claude"], active: true, health: "valid" }],
      agents: [{ name: "claude", native: true, credentials: ["key", "sign-in"] }, { name: "pi", native: true, credentials: ["key"] }],
    }),
    provider("openrouter", { label: "OpenRouter", key_set: true, agents: [{ name: "claude", native: false }] }),
    provider("jira", { protocol: "http", key_set: true, agents: [{ name: "claude", native: false }] }),
    provider("mine", { custom: true, key_set: true, agents: [{ name: "codex", native: false }] }),
  ];
  assert.deepEqual(agentProviders(providers, "claude"), [
    { name: "anthropic", label: "Anthropic", usable: true },
    { name: "openrouter", label: "OpenRouter", usable: true },
    { name: "deepseek", label: "DeepSeek", usable: false },
  ]);
  // Its sign-in isn't pi's, which takes a key.
  assert.deepEqual(agentProviders(providers, "pi"), [{ name: "anthropic", label: "Anthropic", usable: false }]);
  assert.deepEqual(agentProviders(providers, "codex"), [{ name: "mine", label: "mine", usable: true }]);
});

test("an agent's models are its provider's", () => {
  const m = (id: string, ...agents: string[]) => ({ id, agents });
  const list = (name: string, kind: ModelList["kind"], agents: string[], models: ModelList["models"]): ModelList => ({ name, kind, agents, source: "provider", models });
  const models = {
    lists: [
      list("claude", "oauth", ["claude"], [m("opus", "claude"), m("opus", "claude")]),
      list("opencode", "oauth", ["opencode"], [m("openai/gpt", "opencode"), m("anthropic/opus", "opencode")]),
      list("provider/openrouter", "provider", ["claude", "opencode"], [m("vendor/x", "claude", "opencode")]),
    ],
    providers: [{ name: "openai", models: [m("openai/gpt", "opencode")] }, { name: "anthropic", models: null }],
  };
  const agents = (default_provider?: string) => [{ name: "claude", builtin: true, threads: 0, protocols: [], ...(default_provider ? { default_provider } : {}) }] as AgentInfo[];
  const of = (agent: string, via: string, def?: string) => agentModels({ agents: agents(def), providers: [], models }, agent, via);
  assert.deepEqual(of("claude", ""), ["opus"]);
  assert.deepEqual(of("claude", "openrouter"), ["vendor/x"]);
  assert.deepEqual(of("claude", "", "openrouter"), ["vendor/x"]);
  assert.deepEqual(of("claude", "", "anthropic"), ["opus"]);
  assert.deepEqual(of("opencode", ""), ["openai/gpt", "anthropic/opus"]);
  assert.deepEqual(of("opencode", "openai"), ["openai/gpt"]);
  assert.deepEqual(of("opencode", "anthropic"), []);
  assert.deepEqual(agentModels({ agents: [], providers: [], models: null }, "claude", ""), []);
});

test("a model's efforts are its agent's, and one it doesn't take is dropped", () => {
  const models = {
    lists: [
      {
        name: "codex",
        kind: "agent" as const,
        agents: ["codex"],
        source: "agent" as const,
        models: [
          { id: "big", agents: ["codex"], reasoning_efforts: { codex: ["low", "persistent"] } },
          { id: "small", agents: ["codex"], reasoning_efforts: { codex: ["low"] } },
          { id: "unread", agents: ["codex"] },
        ],
      },
    ],
    providers: [],
  };
  const agents = [{ name: "codex", builtin: true, threads: 0, protocols: [], default_model: "small" }] as AgentInfo[];
  const of = (model: string, provider = "") => modelEfforts({ agents, providers: [], models }, "codex", provider, model);
  assert.deepEqual(of("big"), ["low", "persistent"]);
  assert.deepEqual(of(""), ["low"]);
  assert.deepEqual(of("unread"), []);
  assert.deepEqual(of("", "elsewhere"), []);
  assert.equal(keptEffort(of("big"), "persistent"), "persistent");
  assert.equal(keptEffort(of("small"), "persistent"), "");
  assert.equal(keptEffort(of("unread"), "low"), "");
});
