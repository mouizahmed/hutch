import assert from "node:assert/strict";
import { test } from "node:test";
import type { FoundMCPServer } from "./api.ts";
import { groupFoundMCPServers, joinArgs, splitArgs } from "./mcp.ts";

test("groups identical definitions across agents and sorts unique agent tags", () => {
  const found: FoundMCPServer[] = [
    { name: "vercel", agent: "codex", file: ".codex/config.toml", transport: "http", url: "https://mcp.vercel.com", oauth: true },
    { name: "vercel", agent: "claude", file: ".claude.json", transport: "http", url: "https://mcp.vercel.com" },
    { name: "vercel", agent: "claude", file: ".claude/settings.json", transport: "http", url: "https://mcp.vercel.com", added: true },
  ];

  const groups = groupFoundMCPServers(found);
  assert.equal(groups.length, 1);
  const [group] = groups;
  assert.ok(group);
  assert.deepEqual(group.agents, ["claude", "codex"]);
  assert.equal(group.oauth, true);
  assert.equal(group.added, true);
  assert.equal(group.server.name, "vercel");
});

test("keeps separate rows when same name has different definitions", () => {
  const found: FoundMCPServer[] = [
    { name: "vercel", agent: "claude", file: ".claude.json", transport: "http", url: "https://mcp.vercel.com/a" },
    { name: "vercel", agent: "codex", file: ".codex/config.toml", transport: "http", url: "https://mcp.vercel.com/b" },
    { name: "fs", agent: "claude", file: ".claude.json", transport: "stdio", command: "npx", args: ["-y", "server-a"] },
    { name: "fs", agent: "codex", file: ".codex/config.toml", transport: "stdio", command: "npx", args: ["-y", "server-b"] },
  ];

  const groups = groupFoundMCPServers(found);
  assert.equal(groups.length, 4);
});

test("treats reordered header and env names as the same definition", () => {
  const found: FoundMCPServer[] = [
    { name: "api", agent: "claude", file: ".claude.json", transport: "http", url: "https://api.example.com", header_names: ["B", "A"] },
    { name: "api", agent: "codex", file: ".codex/config.toml", transport: "http", url: "https://api.example.com", header_names: ["A", "B"] },
  ];

  const groups = groupFoundMCPServers(found);
  assert.equal(groups.length, 1);
  assert.deepEqual(groups[0]?.agents, ["claude", "codex"]);
});

test("keeps separate rows when header or env names differ", () => {
  const found: FoundMCPServer[] = [
    { name: "api", agent: "claude", file: ".claude.json", transport: "http", url: "https://api.example.com", header_names: ["Authorization"] },
    { name: "api", agent: "codex", file: ".codex/config.toml", transport: "http", url: "https://api.example.com" },
  ];

  const groups = groupFoundMCPServers(found);
  assert.equal(groups.length, 2);
});

test("splitArgs keeps quoted text as one argument", () => {
  assert.deepEqual(splitArgs(`-c "sleep 1"`), ["-c", "sleep 1"]);
  assert.deepEqual(splitArgs(`  -y  @scope/pkg '/tmp/my dir' ""  `), ["-y", "@scope/pkg", "/tmp/my dir", ""]);
  assert.deepEqual(splitArgs(""), []);
});

test("joinArgs round-trips through splitArgs", () => {
  const args = ["-y", "@scope/pkg", "/tmp/my dir", "", `say "hi"`, "it's"];
  assert.deepEqual(splitArgs(joinArgs(args)), args);
});
