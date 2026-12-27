import assert from "node:assert/strict";
import { test } from "node:test";
import { askedLogins, offeredLogins, ownLogins } from "./logins.ts";

test("a profile offers its signed-in agents, GitHub, provider keys, OpenCode Go accounts and MCP servers", () => {
  const offered = offeredLogins({
    agents: [{ name: "claude", authenticated: true }, { name: "codex", authenticated: false }],
    github: 1,
    providers: [
      { name: "openrouter", key_set: true, sign_ins: [] },
      { name: "openai", key_set: false, sign_ins: [{ agents: ["codex"], active: true, health: "valid" }] },
      { name: "opencode-go", key_set: false, sign_ins: [{ agents: ["codex"], active: true, health: "valid" }] },
    ],
    mcp: [{ grant: "mcp/linear" }],
  });
  assert.deepEqual(offered, ["claude", "gh", "provider/openrouter", "provider/opencode-go", "mcp/linear"]);
});

test("nothing is asked for unless the ticks differ from what the box gets on its own", () => {
  const offered = ["claude", "gh"];
  assert.deepEqual(ownLogins(offered, ["*"]), offered);
  assert.deepEqual(ownLogins(offered, ["gh", "codex"]), ["gh"]);
  assert.equal(askedLogins(null, offered), undefined);
  assert.equal(askedLogins(["gh", "claude"], offered), undefined);
  assert.deepEqual(askedLogins(["gh"], offered), ["gh"]);
  assert.deepEqual(askedLogins([], offered), []);
});
