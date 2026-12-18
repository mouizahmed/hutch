import { useEffect, useRef, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import { api, type AgentInfo, type AuthEntry, type ModelProvider, type Provider, errText } from "../lib/api";
import { PixelSelect } from "./PixelSelect";
import { InlineKeyInput } from "./AuthForms";
import { AgentIcon, PixelChevronDown as ChevronDown, PixelPlus as Plus, PixelStar as Star, PixelStarFilled as StarFilled, PixelTrash as Trash2 } from "./PixelIcons";

export function AgentsTabs({
  active,
  onChange,
}: {
  active: "credentials" | "config";
  onChange: (tab: "credentials" | "config") => void;
}) {
  const tabs = [
    { id: "credentials", label: "Credentials" },
    { id: "config", label: "Config" },
  ] as const;
  return (
    <Tabs selectedKey={active} onSelectionChange={(k) => onChange(k === "config" ? "config" : "credentials")}>
      <TabList aria-label="Agents sections" className="flex items-center gap-6 border-b border-line">
        {tabs.map((tab) => (
          <Tab
            key={tab.id}
            id={tab.id}
            className="-mb-px cursor-pointer border-b-2 border-transparent pb-2.5 text-[13px] font-medium text-ink-2 outline-none transition-colors data-focus-visible:text-ink data-hovered:text-ink data-selected:border-accent data-selected:text-ink"
          >
            {tab.label}
          </Tab>
        ))}
      </TabList>
    </Tabs>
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
}: {
  label: string;
  accounts: AuthEntry[];
  disabled: boolean;
  removing: string | null;
  onUse: (account: string) => void;
  onAdd: () => void;
  onRemove: (entry: AuthEntry) => void;
}) {
  const [open, setOpen] = useState(false);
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
    <div ref={ref} className="relative">
      <button
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={`${label} accounts`}
        onClick={() => setOpen((v) => !v)}
        className={`inline-flex h-8 items-center gap-1.5 whitespace-nowrap rounded-[2px] border bg-bg px-2.5 text-[12.5px] font-medium text-ink hover:border-line-strong hover:bg-surface-2 ${
          open ? "border-accent-line" : "border-line-2"
        }`}
      >
        {accounts.length > 1 ? `${accounts.length} Accounts` : "Account"}
        <ChevronDown className="h-4 w-4 text-ink-2" />
      </button>
      {open && (
        <div className="absolute top-full right-0 z-30 mt-1 w-[340px] max-sm:fixed max-sm:inset-x-4 max-sm:top-auto max-sm:w-auto rounded-[2px] border border-line-2 bg-bg shadow-lg">
          <div className="px-3.5 pt-2.5 pb-1 text-[11.5px] text-ink-3">{label}</div>
          <div role="menu" className="pb-1">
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
                  <span className="truncate text-[13px] text-ink" title={entry.account}>
                    {entry.account || "unknown account"}
                  </span>
                  {entry.active && <span className="shrink-0 text-[11.5px] text-ink-3">in use</span>}
                  {(entry.health === "expired" || entry.health === "revoked") && (
                    <span className="shrink-0 text-[11.5px] text-err">{entry.health}</span>
                  )}
                </button>
                <span className="pr-2">
                  <button type="button" disabled={removing === entry.name} onClick={() => onRemove(entry)} aria-label={`Remove ${entry.account ?? label}`}><Trash2 className="h-5 w-5" /></button>
                </span>
              </div>
            ))}
          </div>
          <div className="border-t border-line py-1">
            <button
              type="button"
              role="menuitem"
              onClick={() => {
                setOpen(false);
                onAdd();
              }}
              className="flex w-full items-center gap-2 px-3.5 py-2 text-left text-[13px] text-ink hover:bg-surface-2"
            >
              <Plus className="h-4 w-4" />
              Add another account
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

export function AgentsAuthCards({ agents, providers, profile, modelLists, onLogin, onAddProvider, onSetDefaultAgent, onSetDefaultModel, onChanged, onNotify }: {
  agents: AgentInfo[]; providers: Provider[]; profile: string; modelLists: ModelProvider[] | null;
  onLogin: (provider: string) => void; onAddProvider: () => void;
  onSetDefaultAgent: (name: string) => Promise<void>; onSetDefaultModel: (name: string, model: string) => Promise<void>;
  onChanged: () => Promise<void>; onNotify: (message: string) => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  // The provider choice shown at once, until the saved state comes back.
  const [pendingProvider, setPendingProvider] = useState<Record<string, string>>({});
  const [pendingModel, setPendingModel] = useState<Record<string, string>>({});
  const act = async (id: string, action: () => Promise<unknown>) => {
    setBusy(id);
    try { const result = await action(); if (result && typeof result === "object" && "restart" in result && Array.isArray(result.restart) && result.restart.length) onNotify(`Restart ${result.restart.length} running terminal(s) to apply the change.`); await onChanged(); } catch (e) { onNotify(errText(e, "Could not update provider")); } finally { setBusy(null); }
  };
  const display = (name: string) => agents.find(a => a.name === name)?.display_name || name;
  const sorted = [...agents].sort((a,b) => (a.display_order ?? 0) - (b.display_order ?? 0) || a.name.localeCompare(b.name));
  return <div className="space-y-6">
    <section className="rounded-[2px] border border-line bg-surface">
      <div className="flex items-center justify-between gap-2 border-b border-line px-5 py-2">
        <h2 className="text-[13px] font-medium">Providers</h2>
        <button type="button" onClick={onAddProvider} className="inline-flex h-8 items-center gap-1 border border-line-2 px-3 text-[12px]"><Plus className="h-4 w-4" /> Custom provider</button>
      </div>
      <div className="divide-y divide-line">{providers.map(p => {
        const signIn = p.agents.some(a => a.credentials?.includes("sign-in"));
        const accounts: AuthEntry[] = p.sign_ins.map(a => ({ name: p.name, kind: "oauth", health: a.health, active: a.active, ...(a.account ? {account: a.account} : {}), ...(a.agents[0] ? {adapter: a.agents[0]} : {}) }));
        return <div key={p.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
          <div className="min-w-0"><div className="text-[13px] font-medium">{p.label || p.name} {p.custom && <span className="text-ink-3">· custom</span>}</div>
          <div className="text-[11.5px] text-ink-3">{p.agents.map(a => display(a.name)).join(", ") || "No compatible agents"}</div></div>
          <div className="flex items-center gap-3 max-sm:w-full max-sm:flex-wrap">
            {p.key_url && <a href={p.key_url} target="_blank" rel="noreferrer" className="whitespace-nowrap text-[12px] text-ink-3">Get a key ↗</a>}
            <span className="text-[12px] text-ink-3">{p.key_set ? "Key set" : "No key"}</span>
            <InlineKeyInput label={`${p.label || p.name} API key`} seal={key => api.providerKey(p.name, profile, key)} onSealed={() => void onChanged()} />
            {p.key_set && <button type="button" aria-label={`Remove ${p.name} key`} disabled={!!busy} onClick={() => { if (window.confirm(`Remove the key for ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile, true)); }}><Trash2 className="h-5 w-5" /></button>}
            {signIn && (accounts.length ? <AccountMenu label={p.label || p.name} accounts={accounts} disabled={!!busy} removing={busy} onUse={account => void act(p.name, () => api.useProviderSignIn(p.name, profile, account, accounts.find(a => a.account === account)?.adapter))} onAdd={() => onLogin(p.name)} onRemove={entry => { if (window.confirm(`Remove sign-in ${entry.account || p.name}?`)) void act(p.name, () => api.removeProviderSignIn(p.name, profile, entry.account, entry.adapter)); }} /> : <button type="button" onClick={() => onLogin(p.name)} className="h-8 whitespace-nowrap border border-line-2 px-3 text-[12px]">Sign in</button>)}
            {p.custom && <button type="button" aria-label={`Remove provider ${p.name}`} disabled={!!busy} onClick={() => { if (window.confirm(`Remove provider ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile)); }}><Trash2 className="h-5 w-5" /></button>}
          </div>
        </div>;
      })}</div>
    </section>
    <section className="space-y-2"><h2 className="text-[13px] font-medium">Agents</h2>{sorted.map(agent => {
      const usable = providers.filter(p => p.agents.some(a => a.name === agent.name));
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
      const models = [...new Set((modelLists ?? []).flatMap(l => (l.models ?? []).filter(m => m.agents.includes(agent.name)).map(m => m.id)))].sort();
      if (agent.default_model && !models.includes(agent.default_model)) models.unshift(agent.default_model);
      return <div key={agent.name} className="rounded-[2px] border border-line bg-surface p-4">
        <div className="flex items-center gap-2"><AgentIcon agent={agent.name} className="h-5 w-5" /><span className="min-w-0 flex-1 truncate text-[13px] font-medium">{agent.display_name || agent.name}</span><button type="button" disabled={agent.default} aria-label={agent.default ? "Default agent" : "Make default agent"} onClick={() => void onSetDefaultAgent(agent.name)}>{agent.default ? <StarFilled className="h-5 w-5 text-accent" /> : <Star className="h-5 w-5" />}</button></div>
        <div className="mt-2 text-[12px] text-ink-3">{routeLabel || "No default credential"}</div>
        <div className="mt-3 grid gap-3 sm:grid-cols-2"><label className="text-[12px] text-ink-3">Default provider<PixelSelect ariaLabel={`Default provider for ${agent.name}`} value={pendingProvider[agent.name] ?? (selectedCredential?.value || selectedProvider)} onChange={v => {
          if (v) {
            const [provider = "", credential] = v.split(":");
            setPendingProvider(p => ({ ...p, [agent.name]: v }));
            void act(agent.name, () => api.setAgentProvider(agent.name, profile, provider, credential)).finally(() =>
              setPendingProvider(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name))));
          }
        }} options={[{value: "", label: "Agent default", disabled: true}, ...options]} /></label>
        <label className="text-[12px] text-ink-3">Default model<PixelSelect ariaLabel={`Default model for ${agent.name}`} value={pendingModel[agent.name] ?? (agent.default_model || "")} onChange={v => {
          setPendingModel(p => ({ ...p, [agent.name]: v }));
          void onSetDefaultModel(agent.name, v).finally(() =>
            setPendingModel(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name))));
        }} options={[{value:"",label:modelLists === null ? "Loading models…" : "Agent default"}, ...models.map(m => ({value:m,label:m}))]} /></label></div>
      </div>;
    })}</section>
  </div>;
}
