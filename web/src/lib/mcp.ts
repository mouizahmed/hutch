import type { FoundMCPServer } from "./api.ts";

export interface FoundMCPGroup {
  key: string;
  server: FoundMCPServer;
  agents: string[];
  oauth: boolean;
  added: boolean;
}

function definitionKey(s: FoundMCPServer): string {
  return JSON.stringify([
    s.name,
    s.transport,
    s.url ?? "",
    s.command ?? "",
    s.args ?? [],
    [...(s.header_names ?? [])].sort(),
    [...(s.env_names ?? [])].sort(),
  ]);
}

/** Group identical found MCP server definitions so each is shown once with a tag per agent. */
export function groupFoundMCPServers(found: FoundMCPServer[]): FoundMCPGroup[] {
  const groups = new Map<string, FoundMCPGroup>();
  for (const s of found) {
    const key = definitionKey(s);
    const existing = groups.get(key);
    if (existing) {
      if (!existing.agents.includes(s.agent)) {
        existing.agents.push(s.agent);
      }
      existing.oauth = existing.oauth || Boolean(s.oauth);
      existing.added = existing.added || Boolean(s.added);
    } else {
      groups.set(key, {
        key,
        server: s,
        agents: [s.agent],
        oauth: Boolean(s.oauth),
        added: Boolean(s.added),
      });
    }
  }
  for (const group of groups.values()) {
    group.agents.sort();
  }
  return [...groups.values()];
}

/** Splits a command line into arguments, keeping quoted text ("a b" or 'a b') as one. */
export function splitArgs(raw: string): string[] {
  const out: string[] = [];
  let cur = "";
  let quote = "";
  let started = false;
  for (const ch of raw) {
    if (quote) {
      if (ch === quote) quote = "";
      else cur += ch;
    } else if (ch === '"' || ch === "'") {
      quote = ch;
      started = true;
    } else if (/\s/.test(ch)) {
      if (started) out.push(cur);
      cur = "";
      started = false;
    } else {
      cur += ch;
      started = true;
    }
  }
  if (started) out.push(cur);
  return out;
}

/** Joins arguments into a line splitArgs reads back, quoting those with spaces or quotes. */
export function joinArgs(args: string[]): string {
  return args
    .map((a) => (a !== "" && !/[\s"']/.test(a) ? a : a.includes('"') ? `'${a}'` : `"${a}"`))
    .join(" ");
}
