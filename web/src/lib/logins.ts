import type { AgentInfo, Provider, SharedMCPServer } from "./api.ts";

/** The logins a profile has to grant, by the names a box is granted them. */
export function offeredLogins({
  agents,
  github,
  providers,
  mcp,
}: {
  agents: Pick<AgentInfo, "name" | "authenticated">[];
  github: number;
  providers: Pick<Provider, "name" | "key_set" | "sign_ins">[];
  mcp: (Pick<SharedMCPServer, "grant">)[];
}): string[] {
  return [
    ...new Set([
      ...agents.filter((a) => a.authenticated).map((a) => a.name),
      ...(github ? ["gh"] : []),
      ...providers.filter((p) => p.key_set || (p.name === "opencode-go" && p.sign_ins.length > 0)).map((p) => `provider/${p.name}`),
      ...mcp.map((s) => s.grant),
    ]),
  ];
}

/** Those a box gets unasked, under the credentials setting. */
export const ownLogins = (offered: string[], setting: string[]) =>
  setting.includes("*") ? offered : offered.filter((l) => setting.includes(l));

/** What a create asks for: nothing while the ticks are what the box gets on its own. */
export function askedLogins(ticked: string[] | null, own: string[]): string[] | undefined {
  if (!ticked || (ticked.length === own.length && own.every((l) => ticked.includes(l)))) return undefined;
  return ticked;
}
