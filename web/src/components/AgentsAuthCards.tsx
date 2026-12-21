import { useEffect, useRef, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import { api, type AgentInfo, type AuthEntry, type MCPOAuthSignIn, type MCPOAuthStart, type ModelProvider, type Provider, errText } from "../lib/api";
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
  const tabs = [
    { id: "providers", label: "Providers" },
    { id: "github", label: "GitHub" },
    { id: "config", label: "Config" },
  ] as const;
  return (
    <Tabs selectedKey={active} onSelectionChange={(k) => onChange(k === "config" || k === "github" ? k : "providers")}>
      <TabList aria-label="Agents sections" className="flex items-center gap-6 border-b border-line">
        {tabs.map((tab) => (
          <Tab
            key={tab.id}
            id={tab.id}
            className="-mb-px cursor-pointer border-b-2 border-transparent pb-2.5 text-ui-body font-medium text-ink-2 outline-none transition-colors data-focus-visible:text-ink data-hovered:text-ink data-selected:border-accent data-selected:text-ink"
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
                    <span className="shrink-0 text-ui-meta text-err">{entry.health}</span>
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

export function AgentsAuthCards({ agents, providers, mcpSignIns = [], profile, modelLists, onLogin, onAddProvider, onAddHTTPAPI, onSetDefaultAgent, onSetDefaultModel, onChanged, onNotify }: {
  agents: AgentInfo[]; providers: Provider[]; mcpSignIns?: MCPOAuthSignIn[]; profile: string; modelLists: ModelProvider[] | null;
  onLogin: (provider: string) => void; onAddProvider: () => void; onAddHTTPAPI: () => void;
  onSetDefaultAgent: (name: string) => Promise<void>; onSetDefaultModel: (name: string, model: string) => Promise<void>;
  onChanged: () => Promise<void>; onNotify: (message: string) => void;
}) {
  const [busy, setBusy] = useState<string | null>(null);
  const [mcpOpen, setMCPOpen] = useState(false);
  const [mcpURL, setMCPURL] = useState("");
  const [mcpName, setMCPName] = useState("");
  const [mcpStart, setMCPStart] = useState<MCPOAuthStart | null>(null);
  const [mcpCallback, setMCPCallback] = useState("");
  const [mcpError, setMCPError] = useState("");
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
    <section className="rounded-[2px] border border-line bg-surface">
      <div className="flex items-center justify-between gap-2 border-b border-line px-5 py-2">
        <h2 className="text-ui-section font-medium">Providers</h2>
        <button type="button" onClick={onAddProvider} className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5">
          <Plus className="h-5 w-5" /> Custom provider
        </button>
      </div>
      <div className="divide-y divide-line">{llmProviders.map(p => {
        const signIn = p.agents.some(a => a.credentials?.includes("sign-in"));
        const accounts: AuthEntry[] = p.sign_ins.map(a => ({ name: p.name, kind: "oauth", health: a.health, active: a.active, ...(a.account ? {account: a.account} : {}), ...(a.agents[0] ? {adapter: a.agents[0]} : {}) }));
        return <div key={p.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
          <div className="flex min-w-0 items-center gap-2.5"><AgentIcon agent={p.name} className="h-5 w-5 shrink-0" /><div className="min-w-0"><div className="flex items-baseline gap-2 text-ui-body font-medium">{p.label || p.name} {p.custom && <span className="text-ink-3">· custom</span>}{p.key_url && <a href={p.key_url} target="_blank" rel="noreferrer" className="whitespace-nowrap text-ui-meta font-normal text-ink-3">Get a key ↗</a>}</div>
          <div className="text-ui-meta text-ink-3">{p.agents.map(a => display(a.name)).join(", ") || "No compatible agents"}</div></div></div>
          <div className="relative flex items-center gap-3 max-sm:w-full max-sm:gap-2">
            {keyMenu(p)}
            {signIn && (accounts.length ? <AccountMenu label={p.label || p.name} accounts={accounts} disabled={!!busy} removing={busy} onUse={account => void act(p.name, () => api.useProviderSignIn(p.name, profile, account, accounts.find(a => a.account === account)?.adapter))} onAdd={() => onLogin(p.name)} onRemove={entry => { if (window.confirm(`Remove sign-in ${entry.account || p.name}?`)) void act(p.name, () => api.removeProviderSignIn(p.name, profile, entry.account, entry.adapter)); }} /> : <button type="button" onClick={() => onLogin(p.name)} className="ui-button-secondary whitespace-nowrap bg-bg px-3.5 max-sm:flex-1">Sign in</button>)}
            {p.custom && <button type="button" aria-label={`Remove provider ${p.name}`} disabled={!!busy} className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45" onClick={() => { if (window.confirm(`Remove provider ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile)); }}><Trash2 className="h-5 w-5" /></button>}
          </div>
        </div>;
      })}</div>
    </section>
    <section className="rounded-[2px] border border-line bg-surface">
      <div className="flex items-center justify-between gap-2 border-b border-line px-5 py-2">
        <h2 className="text-ui-section font-medium">HTTP APIs</h2>
        <button type="button" onClick={onAddHTTPAPI} className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5">
          <Plus className="h-5 w-5" /> Add
        </button>
      </div>
      {httpProviders.length === 0 ? (
        <div className="px-5 py-3 text-ui-meta text-ink-3">No HTTP APIs configured.</div>
      ) : (
        <div className="divide-y divide-line">{httpProviders.map(p => (
          <div key={p.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
            <div className="min-w-0">
              <div className="text-ui-body font-medium">{p.name}</div>
              <div className="flex flex-wrap items-center gap-x-2 text-ui-meta text-ink-3">
                <span className="truncate font-mono">{p.hosts?.join(", ") || p.base_url}</span>
                {p.key_env && <span className="font-mono">· {p.key_env}</span>}
              </div>
            </div>
            <div className="relative flex items-center gap-3 max-sm:w-full max-sm:gap-2">
              {keyMenu(p)}
              <button type="button" aria-label={`Remove HTTP API ${p.name}`} disabled={!!busy} className="inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45" onClick={() => { if (window.confirm(`Remove HTTP API ${p.name}?`)) void act(p.name, () => api.removeProvider(p.name, profile)); }}><Trash2 className="h-5 w-5" /></button>
            </div>
          </div>
        ))}</div>
      )}
    </section>
    <section className="rounded-[2px] border border-line bg-surface">
      <div className="flex items-center justify-between gap-2 border-b border-line px-5 py-2">
        <h2 className="text-ui-section font-medium">MCP OAuth</h2>
        <button type="button" onClick={() => { setMCPOpen(o => !o); setMCPStart(null); setMCPError(""); }} className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5">
          <Plus className="h-5 w-5" /> Sign in
        </button>
      </div>
      {mcpOpen && (
        <div className="space-y-3 border-b border-line bg-bg/40 px-5 py-3">
          {!mcpStart ? (
            <form className="flex flex-wrap items-end gap-2" onSubmit={e => {
              e.preventDefault();
              setMCPError("");
              setBusy("mcp:start");
              void api.startMCPOAuth({ profile, url: mcpURL.trim(), ...(mcpName.trim() ? { name: mcpName.trim() } : {}) })
                .then(res => setMCPStart(res))
                .catch((err: unknown) => setMCPError(errText(err, "Could not start MCP sign-in")))
                .finally(() => setBusy(null));
            }}>
              <label className="min-w-[220px] flex-1 text-ui-meta text-ink-3">Server URL<input required type="url" placeholder="https://mcp.example.com/mcp" value={mcpURL} onChange={e => setMCPURL(e.target.value)} className="mt-1 block w-full rounded-[2px] border border-line bg-surface px-2.5 py-1.5 text-ui-body text-ink" /></label>
              <label className="w-40 text-ui-meta text-ink-3">Name (optional)<input type="text" placeholder="example" value={mcpName} onChange={e => setMCPName(e.target.value)} className="mt-1 block w-full rounded-[2px] border border-line bg-surface px-2.5 py-1.5 text-ui-body text-ink" /></label>
              <button type="submit" disabled={busy === "mcp:start"} className="ui-button-primary px-3.5">{busy === "mcp:start" ? "Starting…" : "Continue"}</button>
            </form>
          ) : (
            <form className="space-y-2" onSubmit={e => {
              e.preventDefault();
              setMCPError("");
              setBusy("mcp:complete");
              void api.completeMCPOAuth(mcpStart.session_id, mcpCallback.trim())
                .then(async () => { setMCPOpen(false); setMCPStart(null); setMCPURL(""); setMCPName(""); setMCPCallback(""); await onChanged(); })
                .catch((err: unknown) => setMCPError(errText(err, "Could not complete MCP sign-in")))
                .finally(() => setBusy(null));
            }}>
              <div className="text-ui-meta text-ink-2">Open the sign-in page, approve access, then paste the redirected URL (or code) below:</div>
              <a href={mcpStart.authorize_url} target="_blank" rel="noreferrer" className="inline-block text-ui-meta text-accent underline">Open sign-in for {mcpStart.name} ↗</a>
              <div className="flex flex-wrap items-center gap-2">
                <input required type="text" placeholder="http://127.0.0.1:49152/callback?code=..." value={mcpCallback} onChange={e => setMCPCallback(e.target.value)} className="min-w-[240px] flex-1 rounded-[2px] border border-line bg-surface px-2.5 py-1.5 font-mono text-ui-meta text-ink" />
                <button type="submit" disabled={busy === "mcp:complete"} className="ui-button-primary px-3.5">{busy === "mcp:complete" ? "Finishing…" : "Finish"}</button>
                <button type="button" onClick={() => { setMCPStart(null); setMCPCallback(""); }} className="ui-button-secondary bg-bg px-3">Cancel</button>
              </div>
            </form>
          )}
          {mcpError && <div className="text-ui-meta text-err">{mcpError}</div>}
        </div>
      )}
      {mcpSignIns.length === 0 ? (
        <div className="px-5 py-3 text-ui-meta text-ink-3">No MCP servers signed in on hutchd.</div>
      ) : (
        <div className="divide-y divide-line">{mcpSignIns.map(m => (
          <div key={m.name} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
            <div className="min-w-0">
              <div className="flex items-center gap-2 text-ui-body font-medium">
                <span>{m.name}</span>
                <span className={`text-ui-meta font-normal ${m.health === "revoked" || m.health === "expired" ? "text-err" : "text-ink-3"}`}>
                  {m.health === "revoked" ? "sign in again" : m.health}
                </span>
              </div>
              <div className="truncate font-mono text-ui-meta text-ink-3">mcp/{m.name} · {m.hosts.join(", ")}</div>
            </div>
            <div className="flex items-center gap-2">
              {m.health === "revoked" && (
                <button type="button" onClick={() => { setMCPOpen(true); setMCPURL(m.endpoint_url); setMCPName(m.name); setMCPStart(null); setMCPError(""); }} className="ui-button-secondary bg-bg px-3">Sign in</button>
              )}
              <button type="button" disabled={busy === `mcp:${m.name}`} onClick={() => {
                if (window.confirm(`Sign out of MCP server ${m.name}?`)) {
                  void act(`mcp:${m.name}`, () => api.logoutMCPOAuth(m.name, profile));
                }
              }} className="ui-button-secondary bg-bg px-3">Sign out</button>
            </div>
          </div>
        ))}</div>
      )}
    </section>
    <section className="rounded-[2px] border border-line bg-surface">
      <div className="border-b border-line px-5 py-2"><h2 className="text-ui-section font-medium">Agents</h2></div>
      <div className="divide-y divide-line">{sorted.map(agent => {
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
      const models = [...new Set((modelLists ?? []).flatMap(l => (l.models ?? []).filter(m => m.agents.includes(agent.name)).map(m => m.id)))].sort();
      if (agent.default_model && !models.includes(agent.default_model)) models.unshift(agent.default_model);
      const open = !!openAgent[agent.name];
      const providerValue = pendingProvider[agent.name] ?? (selectedCredential?.value || selectedProvider);
      return <div key={agent.name} className="px-5 py-2">
        <div className="flex items-center justify-between gap-3">
          <button type="button" aria-expanded={open} onClick={() => setOpenAgent(o => ({ ...o, [agent.name]: !open }))} className="flex min-w-0 flex-1 items-center gap-2.5 text-left">
            <ChevronRight className={`h-5 w-5 shrink-0 text-ink-3 transition-transform ${open ? "rotate-90" : ""}`} />
            <AgentIcon agent={agent.name} className="h-5 w-5 shrink-0" />
            <span className="shrink-0 whitespace-nowrap text-ui-body font-medium">{agent.display_name || agent.name}</span>
            <span className="truncate text-ui-meta text-ink-3">{[routeLabel || "No default credential", agent.default_model].filter(Boolean).join(" · ")}</span>
          </button>
          <button type="button" disabled={agent.default} aria-label={agent.default ? "Default agent" : "Make default agent"} onClick={() => void onSetDefaultAgent(agent.name)} className={`inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink ${agent.default ? "cursor-default text-accent" : ""}`}>{agent.default ? <StarFilled className="h-5 w-5 text-accent" /> : <Star className="h-5 w-5" />}</button>
        </div>
        {open && <div className="mt-3 mb-1 grid gap-3 sm:grid-cols-2"><label className="text-ui-meta text-ink-3">Default provider<PixelSelect ariaLabel={`Default provider for ${agent.name}`} value={providerValue} onChange={v => {
          if (v) {
            const [provider = "", credential] = v.split(":");
            setPendingProvider(p => ({ ...p, [agent.name]: v }));
            void act(agent.name, () => api.setAgentProvider(agent.name, profile, provider, credential)).finally(() =>
              setPendingProvider(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name))));
          }
        }} options={[...(providerValue ? [] : [{value: "", label: "Agent default", disabled: true}]), ...options.filter(o => !o.disabled || o.value === providerValue)]} /></label>
        <label className="text-ui-meta text-ink-3">Default model<PixelSelect ariaLabel={`Default model for ${agent.name}`} value={pendingModel[agent.name] ?? (agent.default_model || "")} onChange={v => {
          setPendingModel(p => ({ ...p, [agent.name]: v }));
          void onSetDefaultModel(agent.name, v).finally(() =>
            setPendingModel(p => Object.fromEntries(Object.entries(p).filter(([name]) => name !== agent.name))));
        }} options={[{value:"",label:modelLists === null ? "Loading models…" : "Agent default"}, ...models.map(m => ({value:m,label:m}))]} /></label></div>}
      </div>;
    })}</div></section>
  </div>;
}

/** What the Providers tab looks like while it loads: the profile bar, the providers and the agents. */
export function ProvidersSkeleton() {
  return (
    <div role="status" aria-label="Loading providers and agents" className="space-y-6">
      <div className="space-y-3 rounded-[2px] border border-line bg-surface px-5 py-3.5">
        <SkeletonLine width="44px" className="h-[13px]" />
        <SkeletonLine width="100%" className="h-11" />
        <div className="flex gap-2">
          {[0, 1, 2, 3].map((i) => <SkeletonLine key={i} width="28px" className="h-8" />)}
        </div>
      </div>
      <div className="rounded-[2px] border border-line bg-surface">
        <div className="flex items-center justify-between border-b border-line px-5 py-2">
          <SkeletonLine width="72px" className="h-[14px]" />
          <SkeletonLine width="132px" className="h-11" />
        </div>
        <div className="divide-y divide-line">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <div key={i} className="flex flex-wrap items-center justify-between gap-3 px-5 py-3">
              <div className="flex items-center gap-2.5">
                <SkeletonLine width="20px" className="h-5" />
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
      <div className="rounded-[2px] border border-line bg-surface">
        <div className="border-b border-line px-5 py-2">
          <SkeletonLine width="52px" className="h-[14px]" />
        </div>
        <div className="divide-y divide-line">
          {[0, 1, 2, 3, 4].map((i) => (
            <div key={i} className="flex items-center justify-between gap-3 px-5 py-2">
              <div className="flex min-w-0 flex-1 items-center gap-2.5">
                <SkeletonLine width="20px" className="h-5" />
                <SkeletonLine width="20px" className="h-5" />
                <SkeletonLine width={i % 2 ? "84px" : "104px"} className="h-[13px]" />
                <SkeletonLine width="200px" className="h-[11px] opacity-60 max-sm:hidden" />
              </div>
              <SkeletonLine width="28px" className="h-8" />
            </div>
          ))}
        </div>
      </div>
    </div>
  );
}
