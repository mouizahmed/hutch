import { useEffect, useRef, useState } from "react";
import { api, type AgentInfo, type AuthEntry, type Provider, errText } from "../lib/api";
import type { ProfileModels } from "../lib/models";
import { EffortSelect, ModelPicker } from "./ModelFields";
import { modelEfforts } from "../lib/models";
import { PageTabs } from "./PageTabs";
import { PixelSelect } from "./PixelSelect";
import { InlineKeyInput } from "./AuthForms";
import { SkeletonLine } from "./Loading";
import { AgentIcon, PixelChevronDown as ChevronDown, PixelChevronRight as ChevronRight, PixelPlus as Plus, PixelStar as Star, PixelStarFilled as StarFilled, PixelTrash as Trash2 } from "./PixelIcons";

export type AgentsTab = "providers" | "github" | "config";

export function AgentsTabs({
  active,
  onChange,
}: {
  active: AgentsTab;
  onChange: (tab: AgentsTab) => void;
}) {
  return (
    <PageTabs
      label="Agents sections"
      tabs={[
        ["providers", "Providers"],
        ["github", "GitHub"],
        ["config", "Config"],
      ]}
      active={active}
      onChange={onChange}
    />
  );
}

function AccountMenu({
  label,
  accounts,
  disabled,
  removing,
  onUse,
  onAdd,
  onRemove,
  trigger,
  noun = "accounts",
  addLabel = "Add another account",
  addForm,
}: {
  label: string;
  accounts: AuthEntry[];
  disabled: boolean;
  removing: string | null;
  onUse: (account: string) => void;
  onAdd?: () => void;
  onRemove: (entry: AuthEntry) => void;
  /** The button's text; by default the number of accounts. */
  trigger?: string;
  noun?: string;
  addLabel?: string;
  /** What "add" opens inside the menu, in place of calling onAdd. */
  addForm?: (done: () => void) => React.ReactNode;
}) {
  const [open, setOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) setOpen(false);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setOpen(false);
    };
    window.addEventListener("mousedown", onDown);
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("mousedown", onDown);
      window.removeEventListener("keydown", onKey);
    };
  }, [open]);
  return (
    <div ref={ref} className="relative max-sm:static max-sm:min-w-0 max-sm:flex-1">
      <button
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={`${label} ${noun}`}
        onClick={() => { setOpen((v) => !v); setAdding(false); }}
        className={`inline-flex ui-button items-center gap-1.5 whitespace-nowrap border bg-bg px-3.5 text-ink hover:border-line-strong hover:bg-surface-2 max-sm:w-full max-sm:justify-between ${
          open ? "border-accent-line" : "border-line-2"
        }`}
      >
        <span className="flex min-w-0 items-center gap-1.5">
          <span className="min-w-0 truncate sm:max-w-[240px]" title={accounts.find(a => a.active)?.account}>{trigger ?? (accounts.find(a => a.active)?.account || "Account")}</span>
          {accounts.length > 1 && <span className="shrink-0 text-ink-3">· {accounts.length}</span>}
        </span>
        <ChevronDown className="h-4 w-4 text-ink-2" />
      </button>
      {open && (
        <div className="absolute top-full right-0 z-30 mt-1 w-[340px] max-sm:inset-x-0 max-sm:w-auto rounded-[2px] border border-line-2 bg-bg shadow-lg">
          <div className="px-3.5 pt-2.5 pb-1 text-ui-meta text-ink-3">{label}</div>
          <div role="menu" className={accounts.length ? "pb-1" : ""}>
            {accounts.map((entry) => (
              <div key={entry.account ?? ""} className="group flex items-center hover:bg-surface-2">
                <button
                  type="button"
                  role="menuitemradio"
                  aria-checked={entry.active}
                  disabled={disabled || entry.active || !entry.account}
                  onClick={() => {
                    setOpen(false);
                    if (entry.account) onUse(entry.account);
                  }}
                  className="flex min-w-0 flex-1 items-center gap-2 px-3.5 py-2 text-left disabled:cursor-default"
                >
                  <span className="truncate text-ui-body text-ink" title={entry.account}>
                    {entry.account || "unknown account"}
                  </span>
                  {entry.active && <span className="shrink-0 text-ui-meta text-ink-3">in use</span>}
                  {(entry.health === "expired" || entry.health === "revoked") && (
                    <span className="shrink-0 text-ui-meta text-err">{entry.health === "revoked" ? "sign in again" : entry.health}</span>
                  )}
                </button>
                <span className="pr-2">
                  <button type="button" disabled={removing === entry.name} onClick={() => onRemove(entry)} aria-label={`Remove ${entry.account ?? label}`} className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45"><Trash2 className="h-5 w-5" /></button>
                </span>
              </div>
            ))}
          </div>
          {addForm && adding && (
            <div className="border-t border-line p-2">{addForm(() => { setAdding(false); setOpen(false); })}</div>
          )}
          {(onAdd || addForm) && !adding && (
            <div className="border-t border-line py-1">
              <button
                type="button"
                role="menuitem"
                onClick={() => {
                  if (addForm) {
                    setAdding(true);
                    return;
                  }
                  setOpen(false);
                  onAdd?.();
                }}
                className="flex w-full items-center gap-2 px-3.5 py-2 text-left text-ui-body text-ink hover:bg-surface-2"
              >
                <Plus className="h-4 w-4" />
                {addLabel}
              </button>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

export function AgentsAuthCards({ agents, providers, profile, modelLists, onLogin, onAddProvider, onAddHTTPAPI, onSetDefaultAgent, onSetDefaultModel, onSetDefaultEffort, onChanged, onNotify }: {
  agents: AgentInfo[]; providers: Provider[]; profile: string; modelLists: ProfileModels["models"];
  onLogin: (provider: string) => void; onAddProvider: () => void; onAddHTTPAPI: () => void;
  onSetDefaultAgent: (name: string) => Promise<void>; onSetDefaultModel: (name: string, model: string) => Promise<void>; onSetDefaultEffort: (name: string, effort: string) => Promise<void>;
  onChanged: () => Promise<void>; onNotify: (message: string) => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  // The provider choice shown at once, until the saved state comes back.
  const [openAgent, setOpenAgent] = useState<Record<string, boolean>>({});
  const [pendingProvider, setPendingProvider] = useState<Record<string, string>>({});
  const [pendingModel, setPendingModel] = useState<Record<string, string>>({});
  const act = async (id: string, action: () => Promise<unknown>) => {
    setBusy(id);
    try { const result = await action(); if (result && typeof result === "object" && "restart" in result && Array.isArray(result.restart) && result.restart.length) onNotify(`Restart ${result.restart.length} running terminal(s) to apply the change.`); await onChanged(); } catch (e) { onNotify(errText(e, "Could not update provider")); } finally { setBusy(null); }
  };
  const display = (name: string) => agents.find(a => a.name === name)?.display_name || name;
  const sorted = [...agents].sort((a,b) => (a.display_order ?? 0) - (b.display_order ?? 0) || a.name.localeCompare(b.name));
  const llmProviders = providers.filter(p => p.protocol !== "http");
  const httpProviders = providers.filter(p => p.protocol === "http");
  const keyMenu = (p: Provider) => {
    const keys = p.keys ?? [];
    return <AccountMenu label={p.label || p.name} noun="keys" addLabel={p.key_set ? "Add another key" : "Add a key"} trigger={p.key_set ? (p.key_hint ? `…${p.key_hint}` : "Key set") : "No key"} disabled={!!busy} removing={busy}
      addForm={done => <InlineKeyInput fill label={`${p.label || p.name} API key`} seal={key => api.providerKey(p.name, profile, key)}
        onSealed={() => void onChanged()} open onOpenChange={o => { if (!o) done(); }} />}
      accounts={keys.map(k => ({ name: p.name, kind: "api_key", health: "ok", active: k.active, account: k.hint }))}
      onUse={hint => void act(p.name, () => api.useProviderKey(p.name, profile, hint))}
      onRemove={entry => { if (window.confirm(`Remove the key ending …${entry.account} from ${p.name}?`)) void act(p.name, () => api.removeProviderKey(p.name, profile, entry.account ?? "")); }} />;
  };
  return <div className="space-y-6">
    <section className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium">Providers</h2>
        <button type="button" onClick={onAddProvider} aria-label="Add custom provider" title="Add custom provider" className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink">
          <Plus className="h-6 w-6" />
        </button>
      </div>
      <div className="divide-y-2 divide-bg">{llmProviders.map(p => {
        const signIn = p.agents.some(a => a.credentials?.includes("sign-in"));
        const accounts: AuthEntry[] = p.sign_ins.map(a => ({ name: p.name, kind: "oauth", health: a.health, active: a.active, ...(a.account ? {account: a.account} : {}), ...(a.agents[0] ? {adapter: a.agents[0]} : {}) }));
        return <div key={p.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3 transition-colors hover:bg-surface-2">
          <div className="flex min-w-0 items-center gap-2.5"><AgentIcon agent={p.name} className="h-6 w-6 shrink-0" /><div className="min-w-0"><div className="flex items-baseline gap-2 text-ui-body font-medium">{p.label || p.name} {p.custom && <span className="text-ink-3">· custom</span>}{p.key_url && <a href={p.key_url} target="_blank" rel="noreferrer" className="whitespace-nowrap text-ui-meta font-normal text-ink-3">Get a key ↗</a>}</div>
          <div className="text-ui-meta text-ink-3">{p.agents.map(a => display(a.name)).join(", ") || "No compatible agents"}</div></div></div>
          <div className="relative flex items-center gap-3 max-sm:w-full max-sm:gap-2">
            {signIn && (accounts.length ? <AccountMenu label={p.label || p.name} accounts={accounts} disabled={!!busy} removing={busy} onUse={account => void act(p.name, () => api.useProviderSignIn(p.name, profile, account, accounts.find(a => a.account === account)?.adapter))} onAdd={() => onLogin(p.name)} onRemove={entry => { if (window.confirm(`Remove sign-in ${entry.account || p.name}?`)) void act(p.name, () => api.removeProviderSignIn(p.name, profile, entry.account, entry.adapter)); }} /> : <button type="button" onClick={() => onLogin(p.name)} className="ui-button-secondary whitespace-nowrap bg-bg px-3.5 max-sm:flex-1">Sign in</button>)}
            {keyMenu(p)}
            {p.custom && <button type="button" aria-label={`Remove provider ${p.name}`} disabled={!!busy} className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45" onClick={() => { if (window.confirm(`Remove provider ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile)); }}><Trash2 className="h-6 w-6" /></button>}
          </div>
        </div>;
      })}</div>
    </section>
    <section className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium">HTTP APIs</h2>
        <button type="button" onClick={onAddHTTPAPI} aria-label="Add HTTP API" title="Add HTTP API" className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink">
          <Plus className="h-6 w-6" />
        </button>
      </div>
      {httpProviders.length === 0 ? (
        <div className="px-5 py-3 text-ui-meta text-ink-3">No HTTP APIs configured.</div>
      ) : (
        <div className="divide-y-2 divide-bg">{httpProviders.map(p => (
          <div key={p.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3 transition-colors hover:bg-surface-2">
            <div className="min-w-0">
              <div className="text-ui-body font-medium">{p.name}</div>
              <div className="flex flex-wrap items-center gap-x-2 text-ui-meta text-ink-3">
                <span className="truncate font-mono">{p.hosts?.join(", ") || p.base_url}</span>
                {p.key_env && <span className="font-mono">· {p.key_env}</span>}
              </div>
            </div>
            <div className="relative flex items-center gap-3 max-sm:w-full max-sm:gap-2">
              {keyMenu(p)}
              <button type="button" aria-label={`Remove HTTP API ${p.name}`} disabled={!!busy} className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45" onClick={() => { if (window.confirm(`Remove HTTP API ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile)); }}><Trash2 className="h-6 w-6" /></button>
            </div>
          </div>
        ))}</div>
      )}
    </section>
    <section className="rounded-[2px] bg-surface">
      <div className="ui-card-header"><h2 className="text-ui-section font-medium">Agents</h2></div>
      <div className="divide-y-2 divide-bg">{sorted.map(agent => {
      const usable = llmProviders.filter(p => p.agents.some(a => a.name === agent.name));
      const route = agent.credential;
      const provider = usable.find(p => p.name === route?.provider);
      const routeLabel = [
        provider?.label || route?.provider,
        route?.credential === "key" ? "API key" : route?.credential === "sign-in" ? route.account || "subscription" : "",
        route?.protocol === "anthropic" ? "Anthropic protocol" : route?.protocol === "openai" ? "OpenAI protocol" : "",
      ].filter(Boolean).join(" · ");
      const options = usable.flatMap(p => {
        const label = p.label || p.name;
        const credentials = p.agents.find(a => a.name === agent.name)?.credentials;
        if (!credentials?.includes("sign-in") || !credentials.includes("key")) {
          return [{ value: p.name, label, disabled: !p.key_set }];
        }
        return [
          { value: p.name + ":sign-in", label: label + " · subscription", disabled: !p.sign_ins.some(a => a.agents.includes(agent.name)) },
          { value: p.name + ":key", label: label + " · API key", disabled: !p.key_set },
        ];
      });
      const selectedProvider = agent.default_provider || route?.provider || "";
      const selectedCredential = options.find(o => o.value === `${selectedProvider}:${route?.credential ?? ""}`);
      const open = !!openAgent[agent.name];
      const levels = modelEfforts({ agents, providers, models: modelLists }, agent.name, "", "");
      // A saved one the model doesn't list stays, so it can be removed.
      const efforts = agent.default_effort && !levels.includes(agent.default_effort) ? [...levels, agent.default_effort] : levels;
      const providerValue = pendingProvider[agent.name] ?? (selectedCredential?.value || selectedProvider);
      return <div key={agent.name}>
        <div className="flex items-center justify-between gap-3 px-5 py-2 transition-colors hover:bg-surface-2">
          <button type="button" aria-expanded={open} onClick={() => setOpenAgent(o => ({ ...o, [agent.name]: !open }))} className="flex min-w-0 flex-1 items-center gap-2.5 text-left">
            <ChevronRight className={`h-6 w-6 shrink-0 text-ink-3 transition-transform ${open ? "rotate-90" : ""}`} />
            <AgentIcon agent={agent.name} className="h-6 w-6 shrink-0" />
            <span className="shrink-0 whitespace-nowrap text-ui-body font-medium">{agent.display_name || agent.name}</span>
            <span className="truncate text-ui-meta text-ink-3">{[routeLabel || "No default credential", agent.default_model, agent.default_effort].filter(Boolean).join(" · ")}</span>
          </button>
          <button type="button" disabled={agent.default} aria-label={agent.default ? "Default agent" : "Make default agent"} onClick={() => void onSetDefaultAgent(agent.name)} className={`inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors ${agent.default ? "cursor-default text-accent" : "hover:border-line-2 hover:bg-bg hover:text-ink"}`}>{agent.default ? <StarFilled className="h-6 w-6 text-accent" /> : <Star className="h-6 w-6" />}</button>
        </div>
        {open && <div className="grid gap-3 border-t border-line px-5 pt-3 pb-3 sm:grid-cols-2"><label className="text-ui-meta text-ink-3">Default provider<PixelSelect ariaLabel={`Default provider for ${agent.name}`} value={providerValue} onChange={v => {
          if (v) {
            const [provider = "", credential] = v.split(":");
            setPendingProvider(p => ({ ...p, [agent.name]: v }));
            void act(agent.name, () => api.setAgentProvider(agent.name, profile, provider, credential)).finally(() =>
              setPendingProvider(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name))));
          }
        }} options={[...(providerValue ? [] : [{value: "", label: "Agent default", disabled: true}]), ...options.filter(o => !o.disabled || o.value === providerValue)]} /></label>
        <div className="text-ui-meta text-ink-3">Default model<ModelPicker key={`${selectedProvider} ${agent.default_model}`} ariaLabel={`Default model for ${agent.name}`} from={{ agents, providers, models: modelLists }} agent={agent.name} provider="" placeholder="Agent default"
          value={pendingModel[agent.name] ?? (agent.default_model || "")} onChange={v => setPendingModel(p => ({ ...p, [agent.name]: v }))} onCommit={v => {
            const settle = () => setPendingModel(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name)));
            if (v === (agent.default_model || "")) return settle();
            void onSetDefaultModel(agent.name, v).finally(settle);
          }} /></div>
        {efforts.length > 0 && <div className="text-ui-meta text-ink-3">Default reasoning effort<EffortSelect ariaLabel={`Default reasoning effort for ${agent.name}`} levels={efforts} value={agent.default_effort ?? ""} unset="Agent default" onChange={v => void onSetDefaultEffort(agent.name, v)} /></div>}</div>}
      </div>;
    })}</div></section>
  </div>;
}

/** What the Providers tab looks like while it loads: the profile bar, the providers and the agents. */
export function ProvidersSkeleton() {
  return (
    <div role="status" aria-label="Loading providers and agents" className="space-y-6">
      <div className="space-y-3 rounded-[2px] bg-surface px-5 py-3.5">
        <SkeletonLine width="44px" className="h-[13px]" />
        <SkeletonLine width="100%" className="h-11" />
        <div className="flex gap-2">
          {[0, 1, 2, 3].map((i) => <SkeletonLine key={i} width="44px" className="h-11" />)}
        </div>
      </div>
      <div className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <SkeletonLine width="72px" className="h-[14px]" />
          <SkeletonLine width="132px" className="h-11" />
        </div>
        <div className="divide-y-2 divide-bg">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <div key={i} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
              <div className="flex items-center gap-2.5">
                <SkeletonLine width="24px" className="h-6" />
                <div className="space-y-1.5">
                  <SkeletonLine width={i % 2 ? "96px" : "120px"} className="h-[13px]" />
                  <SkeletonLine width="150px" className="h-[11px] opacity-60" />
                </div>
              </div>
              <div className="flex items-center gap-3 max-sm:w-full max-sm:gap-2">
                <SkeletonLine width="100px" className="h-11 max-sm:flex-1" />
                {i < 3 && <SkeletonLine width="116px" className="h-11 max-sm:flex-1" />}
              </div>
            </div>
          ))}
        </div>
      </div>
      <div className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <SkeletonLine width="52px" className="h-[14px]" />
        </div>
        <div className="divide-y-2 divide-bg">
          {[0, 1, 2, 3, 4].map((i) => (
            <div key={i} className="flex items-center justify-between gap-3 px-5 py-2">
              <div className="flex min-w-0 flex-1 items-center gap-2.5">
                <SkeletonLine width="24px" className="h-6" />
                <SkeletonLine width="24px" className="h-6" />
                <SkeletonLine width={i % 2 ? "84px" : "104px"} className="h-[13px]" />
                <SkeletonLine width="200px" className="h-[11px] opacity-60 max-sm:hidden" />
              </div>
              <SkeletonLine width="44px" className="h-11" />
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
