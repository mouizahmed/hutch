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
