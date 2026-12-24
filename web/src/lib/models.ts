// Which providers and models an agent can be pointed at. Pure, so node can test it.
import type { AgentInfo, ModelList, ModelProvider, Provider } from "./api.ts";

/** What a credential profile offers its agents. */
export interface ProfileModels {
  agents: AgentInfo[];
  providers: Provider[];
  /** Its models by provider, and by login; null while they load. */
  models: { providers: ModelProvider[]; lists: ModelList[] } | null;
}

export interface ProviderOption {
  name: string;
  label: string;
  /** It has a key, or a sign-in the agent can use. */
  usable: boolean;
}

/** The providers agent can use, those with a credential first. */
export function agentProviders(providers: Provider[], agent: string): ProviderOption[] {
  return providers
    .flatMap((p) => {
      const with_ = p.agents.find((a) => a.name === agent);
      if (!with_ || p.protocol === "http") return [];
      const takes = with_.credentials ?? ["key"];
      const usable = (takes.includes("key") && p.key_set) || (takes.includes("sign-in") && p.sign_ins.some((s) => s.agents.includes(agent)));
      return [{ name: p.name, label: p.label ?? p.name, usable }];
    })
    .sort((a, b) => Number(b.usable) - Number(a.usable));
}

/** The provider agent uses when none is given: the profile's default for it, else
 * the one it's signed in to, else the only one it can use. */
export function defaultProvider({ agents, providers }: Pick<ProfileModels, "agents" | "providers">, agent: string): string {
  const info = agents.find((a) => a.name === agent);
  const [only, ...others] = agentProviders(providers, agent);
  return info?.default_provider || info?.credential?.provider || (others.length === 0 ? (only?.name ?? "") : "");
}

/** The models agent can run through provider, or with none given, through its default. */
export function agentModels(from: ProfileModels, agent: string, provider: string): string[] {
  const { models } = from;
  if (!models) return [];
  const via = provider || defaultProvider(from, agent);
  // A gateway's list is its own; an agent's logins are listed together.
  const gateway = models.lists.find((l) => l.name === `provider/${via}` && l.agents.includes(agent));
  const lists = gateway ? [gateway] : provider ? models.providers.filter((p) => p.name === provider) : models.lists.filter((l) => l.kind !== "provider");
  return [...new Set(lists.flatMap((l) => (l.models ?? []).filter((m) => m.agents.includes(agent)).map((m) => m.id)))];
}
