import { useEffect, useRef, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import { api, type AgentInfo, type AuthEntry, type ModelList } from "../lib/api";
import { PixelSelect } from "./PixelSelect";
import { InlineKeyInput, removalOf, type ProviderPreset } from "./AuthForms";
import { SkeletonLine } from "./Loading";
import {
  AgentIcon,
  PixelChevronDown as ChevronDown,
  PixelChevronRight as ChevronRight,
  PixelExternalLink as ExternalLink,
  PixelLogOut as LogOut,
  PixelPlus as Plus,
  PixelStar as Star,
  PixelStarFilled as StarFilled,
  PixelTrash as Trash2,
} from "./PixelIcons";

interface AuthUsageEntry {
  box: string;
  login: string;
  requests: number;
}

interface PresetRow extends ProviderPreset {
  label: string;
  linkLabel: string;
  linkHref: string;
}

interface KeySlotRow {
  slot: string;
  label: string;
  linkLabel: string;
  linkHref: string;
}

interface AgentAuthSpec {
  displayName: string;
  mode: "single" | "multi";
  oauth?: {
    label: string;
    linkLabel?: string;
    linkHref?: string;
  };
  apiKey?: {
    label: string;
    linkLabel: string;
    linkHref: string;
  };
  keySlots?: KeySlotRow[];
  protocols: Array<"anthropic" | "openai">;
  presets: PresetRow[];
}

const MULTI_PROVIDER_SLOTS: KeySlotRow[] = [
  {
    slot: "anthropic",
    label: "Anthropic API key",
    linkLabel: "Get a key",
    linkHref: "https://console.anthropic.com/settings/keys",
  },
  {
    slot: "openai",
    label: "OpenAI API key",
    linkLabel: "Get a key",
    linkHref: "https://platform.openai.com/api-keys",
  },
  {
    slot: "openrouter",
    label: "OpenRouter API key",
    linkLabel: "Get a key",
    linkHref: "https://openrouter.ai/settings/keys",
  },
  {
    slot: "gemini",
    label: "Google AI Studio API key",
    linkLabel: "Get a key",
    linkHref: "https://aistudio.google.com/apikey",
  },
  {
    slot: "xai",
    label: "xAI API key",
    linkLabel: "Get a key",
    linkHref: "https://console.x.ai/",
  },
  {
    slot: "mistral",
    label: "Mistral API key",
    linkLabel: "Get a key",
    linkHref: "https://console.mistral.ai/api-keys",
  },
];

const PRESET_OPENROUTER_ANTHROPIC: PresetRow = {
  name: "openrouter",
  label: "OpenRouter API key",
  protocol: "anthropic",
  baseURL: "https://openrouter.ai/api",
  linkLabel: "Get a key",
  linkHref: "https://openrouter.ai/settings/keys",
};

const PRESET_OPENROUTER_OPENAI: PresetRow = {
  name: "openrouter",
  label: "OpenRouter API key",
  protocol: "openai",
  baseURL: "https://openrouter.ai/api/v1",
  linkLabel: "Get a key",
  linkHref: "https://openrouter.ai/settings/keys",
};

const PRESET_VERCEL: PresetRow = {
  name: "vercel",
  label: "Vercel AI Gateway API key",
  protocol: "anthropic",
  baseURL: "https://ai-gateway.vercel.sh",
  linkLabel: "Get a key",
  linkHref: "https://vercel.com/dashboard",
};

const PRESET_DEEPSEEK_ANTHROPIC: PresetRow = {
  name: "deepseek",
  label: "DeepSeek API key",
  protocol: "anthropic",
  baseURL: "https://api.deepseek.com/anthropic",
  linkLabel: "Get a key",
  linkHref: "https://platform.deepseek.com/api_keys",
};

const PRESET_DEEPSEEK_OPENAI: PresetRow = {
  name: "deepseek",
  label: "DeepSeek API key",
  protocol: "openai",
  baseURL: "https://api.deepseek.com/v1",
  linkLabel: "Get a key",
  linkHref: "https://platform.deepseek.com/api_keys",
};

const AGENT_SPECS: Record<string, AgentAuthSpec> = {
  claude: {
    displayName: "Claude Code",
    mode: "single",
    oauth: {
      label: "Claude subscription",
      linkLabel: "Get a plan",
      linkHref: "https://claude.ai/upgrade",
    },
    apiKey: {
      label: "Anthropic API key",
      linkLabel: "Get a key",
      linkHref: "https://console.anthropic.com/settings/keys",
    },
    protocols: ["anthropic"],
    presets: [PRESET_OPENROUTER_ANTHROPIC, PRESET_VERCEL, PRESET_DEEPSEEK_ANTHROPIC],
  },
  codex: {
    displayName: "Codex",
    mode: "single",
    oauth: {
      label: "ChatGPT subscription",
      linkLabel: "Get a plan",
      linkHref: "https://chatgpt.com/#pricing",
    },
    apiKey: {
      label: "OpenAI API key",
      linkLabel: "Get a key",
      linkHref: "https://platform.openai.com/api-keys",
    },
    protocols: ["openai"],
    presets: [PRESET_OPENROUTER_OPENAI, PRESET_DEEPSEEK_OPENAI],
  },
  pi: {
    displayName: "pi",
    mode: "multi",
    keySlots: MULTI_PROVIDER_SLOTS,
    protocols: ["anthropic", "openai"],
    presets: [PRESET_VERCEL, PRESET_DEEPSEEK_OPENAI],
  },
  opencode: {
    displayName: "OpenCode",
    mode: "multi",
    oauth: {
      label: "ChatGPT subscription",
      linkLabel: "Get a plan",
      linkHref: "https://chatgpt.com/#pricing",
    },
    keySlots: MULTI_PROVIDER_SLOTS,
    protocols: ["anthropic", "openai"],
    presets: [PRESET_VERCEL, PRESET_DEEPSEEK_OPENAI],
  },
  agy: {
    displayName: "Antigravity",
    mode: "single",
    oauth: {
      label: "Google sign-in",
    },
    apiKey: {
      label: "Gemini API key",
      linkLabel: "Get a key",
      linkHref: "https://aistudio.google.com/apikey",
    },
    protocols: [],
    presets: [],
  },
};

const AGENT_ORDER = ["claude", "codex", "pi", "opencode", "agy"];

function specFor(agent: AgentInfo, hasOAuth: boolean): AgentAuthSpec {
  const known = AGENT_SPECS[agent.name.toLowerCase()];
  if (known) return known;
  return {
    displayName: agent.name,
    mode: "single",
    ...(hasOAuth ? { oauth: { label: "OAuth sign-in" } } : {}),
    apiKey: {
      label: `${agent.name} API key`,
      linkLabel: "Add key",
      linkHref: "",
    },
    protocols: ["anthropic", "openai"],
    presets: [],
  };
}

function isHealthy(entry: AuthEntry): boolean {
  return entry.health === "valid" || entry.health === "api_key" || entry.health === "expiring";
}

function healthDotClass(health: string): string {
  if (health === "valid" || health === "api_key" || health === "expiring") return "bg-ok-dot";
  if (health === "expired" || health === "revoked") return "bg-err";
  return "bg-ink-3";
}

function requestCount(usage: AuthUsageEntry[], name: string): number {
  return usage
    .filter((x) => x.login === name || x.login === `auth/${name}`)
    .reduce((n, x) => n + x.requests, 0);
}

function providerShortName(entry: AuthEntry): string {
  return entry.name.replace(/^provider\//, "");
}

function ExternalLinkHint({ label, href }: { label: string; href: string }) {
  if (!href) return null;
  return (
    <a
      href={href}
      target="_blank"
      rel="noreferrer"
      className="inline-flex items-center gap-1.5 text-[12px] text-ink-3 transition-colors hover:text-ink"
    >
      <span>{label}</span>
      <ExternalLink className="h-5 w-5" />
    </a>
  );
}

function RemoveIconButton({
  entry,
  removing,
  onRemove,
}: {
  entry: AuthEntry;
  removing: boolean;
  onRemove: (entry: AuthEntry) => void;
}) {
  const how = removalOf(entry);
  if (!how) return null;
  const isOAuth = entry.kind === "oauth";
  return (
    <button
      type="button"
      disabled={removing}
      onClick={() => onRemove(entry)}
      title={isOAuth ? "Log out" : "Remove"}
      aria-label={isOAuth ? `Log out ${entry.name}` : `Remove ${entry.name}`}
      className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45"
    >
      {isOAuth ? <LogOut className="h-5 w-5" /> : <Trash2 className="h-5 w-5" />}
    </button>
  );
}

/**
 * DefaultStar marks the credential profile's default agent: the one a thread
 * or run in its boxes gets when it names none. Starring another agent moves the default; the
 * starred one can't be unstarred, since some agent is always the default.
 */
function DefaultStar({
  agent,
  onSetDefaultAgent,
}: {
  agent: AgentInfo;
  onSetDefaultAgent: (agent: string) => Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const label = agent.default ? "Default agent" : "Make default agent";
  return (
    <button
      type="button"
      aria-pressed={agent.default ?? false}
      aria-label={label}
      title={label}
      disabled={busy || agent.default}
      onClick={() => {
        setBusy(true);
        void onSetDefaultAgent(agent.name).finally(() => setBusy(false));
      }}
      className={`mr-5 inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent transition-colors ${
        agent.default
          ? "cursor-default text-accent"
          : "cursor-pointer text-ink-3 hover:border-line-2 hover:bg-surface hover:text-ink disabled:opacity-50"
      }`}
    >
      {agent.default ? <StarFilled className="h-5 w-5" /> : <Star className="h-5 w-5" />}
    </button>
  );
}

/**
 * AgentDefaults sets the model a thread or run of this agent gets when it
 * names none, in the credential profile being configured. The model choices are
 * the models this agent's logins list (not a custom provider's, which a default
 * never applies to), plus the current value if they don't list it.
 */
function AgentDefaults({
  agent,
  modelLists,
  onSetDefaultModel,
}: {
  agent: AgentInfo;
  modelLists: ModelList[] | null;
  onSetDefaultModel: (agent: string, model: string) => Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const current = agent.default_model ?? "";
  const listed = [
    ...new Set(
      (modelLists ?? [])
        .filter((l) => l.kind !== "provider")
        .flatMap((l) => l.models.filter((m) => m.agents.includes(agent.name)).map((m) => m.id)),
    ),
  ].sort();
  const choices = current && !listed.includes(current) ? [current, ...listed] : listed;
  const run = async (fn: () => Promise<void>) => {
    setBusy(true);
    try {
      await fn();
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="border-t border-line px-5 py-3">
      <label className="block space-y-2 text-[12px]">
        <span className="block text-ink-3">Default model</span>
        <PixelSelect
          ariaLabel={`Default model for ${agent.name}`}
          value={current}
          onChange={(v) => void run(() => onSetDefaultModel(agent.name, v))}
          options={[
            { value: "", label: modelLists === null ? "Loading models…" : "The agent's own default" },
            ...choices.map((id) => ({ value: id, label: id })),
          ]}
          className={busy ? "opacity-60" : ""}
        />
      </label>
    </div>
  );
}

function ActiveMeta({ entry, requests }: { entry: AuthEntry; requests: number }) {
  const showHealth = entry.health === "expired" || entry.health === "revoked";
  return (
    <span className="inline-flex items-center gap-2 font-mono text-[11.5px] text-ink-2">
      {showHealth && (
        <span className="inline-flex items-center gap-1.5 text-err">
          <span className={`h-1.5 w-1.5 rounded-full ${healthDotClass(entry.health)}`} />
          {entry.health}
        </span>
      )}
      {entry.account && (
        <span className="max-w-[260px] truncate text-ink" title={entry.account}>
          {entry.account}
        </span>
      )}
      {entry.protocol && <span className="text-ink-3">{entry.protocol}</span>}
      {requests > 0 && <span className="text-ink-3">{requests.toLocaleString()} req</span>}
    </span>
  );
}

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

/**
 * AccountMenu lists an agent's sign-ins, one per account: pick one to use it,
 * sign in to another, or sign out of one. Only one is in use at a time.
 */
function AccountMenu({
  agent,
  label,
  accounts,
  disabled,
  removing,
  onUse,
  onAdd,
  onRemove,
}: {
  agent: string;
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
  // Claude, Codex and OpenCode switch running boxes live; Antigravity rewrites their login files.
  const hint =
    agent === "claude" || agent === "codex" || agent === "opencode"
      ? "Out of usage? Pick another account. Every box on this profile switches at once, with no restart."
      : "Out of usage? Pick another account. Boxes on this profile switch, and their running terminals for it restart.";
  return (
    <div ref={ref} className="relative">
      <button
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        aria-label={`${label} accounts`}
        onClick={() => setOpen((v) => !v)}
        className={`inline-flex h-8 items-center gap-1.5 rounded-[2px] border bg-bg px-2.5 text-[12.5px] font-medium text-ink hover:border-line-strong hover:bg-surface-2 ${
          open ? "border-accent-line" : "border-line-2"
        }`}
      >
        {accounts.length > 1 && (
          <span className="rounded-[2px] bg-surface-2 px-1.5 font-mono text-[11px] text-ink-2">{accounts.length}</span>
        )}
        {accounts.length > 1 ? "Accounts" : "Account"}
        <ChevronDown className="h-4 w-4 text-ink-2" />
      </button>
      {open && (
        <div className="absolute top-full right-0 z-30 mt-1 w-[min(340px,calc(100vw-32px))] rounded-[2px] border border-line-2 bg-bg shadow-lg">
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
                  <RemoveIconButton entry={entry} removing={removing === entry.name} onRemove={onRemove} />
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
          <p className="border-t border-line px-3.5 py-2.5 text-[11.5px] leading-snug text-ink-3">{hint}</p>
        </div>
      )}
    </div>
  );
}

function UseCredentialButton({ entry, disabled, onUse, label }: {
  entry: AuthEntry;
  disabled: boolean;
  onUse: () => void;
  label?: string;
}) {
  if (entry.active) return <span className="text-[12.5px] font-medium text-ink">Active</span>;
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onUse}
      className="inline-flex h-8 items-center rounded-[2px] border border-line-2 bg-bg px-3.5 text-[12.5px] font-medium text-ink hover:bg-surface-2 disabled:opacity-50"
    >
      {label ?? (entry.kind === "api_key" ? "Use API key" : "Use sign-in")}
    </button>
  );
}

export function AgentsAuthCards({
  agents,
  entries,
  usage,
  oauthReady,
  loading,
  removing,
  profile,
  onLogin,
  onSealed,
  onAddProvider,
  onRemove,
  onUseAuth,
  modelLists,
  onSetDefaultAgent,
  onSetDefaultModel,
}: {
  /** The credential profile being configured: every row is its. */
  profile: string;
  agents: AgentInfo[];
  entries: AuthEntry[];
  usage: AuthUsageEntry[];
  oauthReady: Set<string>;
  loading: boolean;
  removing: string | null;
  onLogin: (adapter: string) => void;
  /** A key typed on a row was sealed in the profile. */
  onSealed: (entry: AuthEntry) => void;
  /** Opens the custom provider form. */
  onAddProvider: () => void;
  onRemove: (entry: AuthEntry) => void;
  onUseAuth: (agent: string, method: "sign-in" | "api-key", account?: string) => Promise<void>;
  /** The models each login lists (GET /v1/models); null while they load. */
  modelLists: ModelList[] | null;
  onSetDefaultAgent: (agent: string) => Promise<void>;
  onSetDefaultModel: (agent: string, model: string) => Promise<void>;
}) {
  const [switching, setSwitching] = useState(false);
  const switchAuth = async (agent: string, method: "sign-in" | "api-key", account?: string) => {
    setSwitching(true);
    try {
      await onUseAuth(agent, method, account);
    } finally {
      setSwitching(false);
    }
  };
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());

  const toggle = (name: string) => {
    setExpanded((prev) => {
      const next = new Set(prev);
      if (next.has(name)) next.delete(name);
      else next.add(name);
      return next;
    });
  };

  if (loading && agents.length === 0) {
    return (
      <div role="status" aria-label="Loading agents" className="space-y-2.5">
        {[0, 1, 2, 3, 4].map((i) => (
          <div
            key={i}
            className="flex h-[56px] items-center gap-3.5 rounded-[2px] border border-line bg-surface px-5"
          >
            <SkeletonLine width="14px" className="h-3.5 opacity-50" />
            <SkeletonLine width="20px" className="h-5 opacity-70" />
            <SkeletonLine width={i % 2 === 0 ? "110px" : "82px"} className="h-[13px]" />
            <SkeletonLine width="128px" className="h-[11px] opacity-60" />
          </div>
        ))}
      </div>
    );
  }

  const sortedAgents = [...agents].sort((a, b) => {
    const ai = AGENT_ORDER.indexOf(a.name.toLowerCase());
    const bi = AGENT_ORDER.indexOf(b.name.toLowerCase());
    if (ai !== -1 && bi !== -1) return ai - bi;
    if (ai !== -1) return -1;
    if (bi !== -1) return 1;
    return a.name.localeCompare(b.name);
  });

  const providerEntries = entries.filter((e) => e.kind === "provider");
  const agentNames = new Set(agents.map((a) => a.name));
  const otherEntries = entries.filter(
    (e) =>
      e.kind !== "provider" &&
      !agentNames.has(e.adapter || (e.name.split(":")[0] ?? e.name)),
  );
  // A known key's row seals it in the profile being configured.
  const sealKey = (name: string) => (key: string) => api.sealAuth({ name, profile, kind: "api_key", api_key: key });
  const sealPreset = (preset: ProviderPreset) => (key: string) =>
    api.sealAuth({
      name: preset.name,
      profile,
      kind: "provider",
      api_key: key,
      base_url: preset.baseURL,
      protocol: preset.protocol,
      header: preset.header,
    });

  return (
    <div className="space-y-6">
      <div className="space-y-2.5">
        {sortedAgents.map((agent) => {
          const spec = specFor(agent, oauthReady.has(agent.name));
          const isOpen = expanded.has(agent.name);
          const agentEntries = entries.filter(
            (e) =>
              e.kind !== "provider" &&
              (e.adapter === agent.name || e.name === agent.name || e.name.startsWith(`${agent.name}:`)),
          );
          // A multi-provider agent can have both a login and a key under its own
          // name (OpenCode's ChatGPT login and its Anthropic key), told apart by kind.
          const oauthEntry = agentEntries.find((e) => e.name === agent.name && e.kind === "oauth");
          const apiKeyEntry = agentEntries.find((e) => e.name === agent.name && e.kind === "api_key");
          // Sign-ins to the agent's other accounts, after the active one's.
          const otherSignIns = agentEntries.filter(
            (e) => e.name === agent.name && e.kind === "oauth" && e !== oauthEntry,
          );
          const canSwitch = spec.mode === "single" && Boolean(oauthEntry?.active || apiKeyEntry?.active);
          const defaultEntry =
            (oauthEntry && oauthEntry.health !== "missing" ? oauthEntry : undefined) ??
            apiKeyEntry ??
            agentEntries.find((e) => e.name === agent.name);
          // An agent's key slots are logins named <agent>:<slot>, like opencode:openai.
          const slotEntries = agentEntries.filter((e) => e.name !== agent.name);
          const slotRows = (spec.keySlots ?? []).map((row) => {
            // The agent's own key satisfies the `anthropic` slot.
            const match =
              slotEntries.find((e) => e.name === `${agent.name}:${row.slot}`) ??
              (row.slot === "anthropic" ? apiKeyEntry : undefined);
            return { row, entry: match };
          });
          const canOAuth = Boolean(spec.oauth && oauthReady.has(agent.name));
          // An agent with one sign-in per account lists them in a menu on its sign-in row.
          const accountMenu =
            canOAuth && Boolean(oauthEntry) && oauthEntry?.health !== "missing";

          const compatibleProviders = providerEntries.filter(
            (p) =>
              spec.protocols.length > 0 &&
              (!p.protocol || spec.protocols.includes(p.protocol as "anthropic" | "openai")),
          );
          const matchedPresetProviders = new Set<string>();
          const presetRows = spec.presets.map((preset) => {
            const match = compatibleProviders.find(
              (p) => providerShortName(p).toLowerCase() === preset.name.toLowerCase(),
            );
            if (match) matchedPresetProviders.add(match.name);
            return { preset, entry: match };
          });
          const extraProviders = compatibleProviders.filter((p) => !matchedPresetProviders.has(p.name));

          const totalRequests = [...new Set(agentEntries.map((entry) => entry.name))]
            .reduce((sum, name) => sum + requestCount(usage, name), 0);

          // Summary text & status dot for the collapsed header row.
          const totalMethods =
            (canOAuth ? 1 : 0) +
            (spec.apiKey ? 1 : 0) +
            slotRows.length +
            presetRows.length +
            extraProviders.length;
          const enabledMethods =
            (oauthEntry && isHealthy(oauthEntry) ? 1 : 0) +
            (spec.apiKey && apiKeyEntry && isHealthy(apiKeyEntry) ? 1 : 0) +
            slotRows.filter((r) => r.entry && isHealthy(r.entry)).length +
            presetRows.filter((r) => r.entry && isHealthy(r.entry)).length +
            extraProviders.filter((p) => isHealthy(p)).length;

          let dotState = "none";
          let summary = "no credential";
          if (spec.mode === "multi") {
            if (enabledMethods > 0) {
              dotState = "valid";
              summary = `${enabledMethods} of ${totalMethods} enabled`;
            } else if (defaultEntry && defaultEntry.health !== "missing") {
              dotState = defaultEntry.health;
              summary = defaultEntry.health;
            } else {
              summary = `0 of ${totalMethods} enabled`;
            }
          } else {
            if (oauthEntry && oauthEntry.health !== "missing" && !apiKeyEntry?.active) {
              dotState = oauthEntry.health;
              summary =
                isHealthy(oauthEntry)
                  ? (spec.oauth?.label ?? "OAuth")
                  : `${spec.oauth?.label ?? "OAuth"} · ${oauthEntry.health}`;
            } else if (apiKeyEntry && apiKeyEntry.health !== "missing") {
              dotState = apiKeyEntry.health;
              summary = spec.apiKey?.label ?? "API key";
            } else if (compatibleProviders.length > 0) {
              dotState = "valid";
              summary = `${compatibleProviders.length} provider${compatibleProviders.length === 1 ? "" : "s"}`;
            }
          }

          return (
            <div key={agent.name} className="overflow-hidden rounded-[2px] border border-line bg-surface">
              <div className="flex items-center transition-colors hover:bg-surface-2">
                <button
                  type="button"
                  aria-expanded={isOpen}
                  onClick={() => toggle(agent.name)}
                  className="inset-focus flex min-w-0 flex-1 items-center gap-3.5 py-3.5 pl-5 pr-2 text-left"
                >
                  <ChevronRight
                    className={`h-5 w-5 shrink-0 text-ink-2 transition-transform duration-200 ease-out ${
                      isOpen ? "rotate-90 text-ink" : ""
                    }`}
                  />
                  <AgentIcon agent={agent.name} className="h-5 w-5 shrink-0 text-ink-2" />
                  <span className="text-[14px] font-medium text-ink">{spec.displayName}</span>
                  <span className={`h-2 w-2 shrink-0 rounded-full ${healthDotClass(dotState)}`} />
                  <span className="min-w-0 truncate text-[12.5px] text-ink-2">{summary}</span>
                  <span className="ml-auto flex shrink-0 items-center gap-3 font-mono text-[11.5px] text-ink-3">
                    {totalRequests > 0 && <span>{totalRequests.toLocaleString()} req</span>}
                    {agent.threads > 0 && (
                      <span className="text-ink-2">
                        {agent.threads} active {agent.threads === 1 ? "thread" : "threads"}
                      </span>
                    )}
                  </span>
                </button>
                <DefaultStar agent={agent} onSetDefaultAgent={onSetDefaultAgent} />
              </div>

              {isOpen && (
                <div className="border-t border-line">
                  <div className="flex flex-wrap items-center justify-between gap-2 px-5 py-2.5 text-[11.5px] text-ink-3">
                    <span>{spec.mode === "multi" ? "Auth methods" : "Auth method"}</span>
                    <span>
                      {spec.mode === "multi"
                        ? "any combination · each one unlocks its models"
                        : "one at a time · --provider also supported"}
                    </span>
                  </div>

                  <div className="divide-y divide-line border-t border-line">
                    {/* OAuth subscription row */}
                    {spec.oauth && (canOAuth || oauthEntry) && (
                      <div
                        className={`flex flex-wrap items-center justify-between gap-3 px-5 py-2 ${
                          oauthEntry && (canSwitch ? oauthEntry.active : isHealthy(oauthEntry)) ? "bg-accent-bg" : "bg-surface"
                        }`}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <span className="text-[13.5px] text-ink">{spec.oauth.label}</span>
                          {oauthEntry && oauthEntry.health !== "missing" && (
                            <ActiveMeta entry={oauthEntry} requests={requestCount(usage, oauthEntry.name)} />
                          )}
                        </div>
                        <div className="flex items-center gap-3">
                          {(!oauthEntry || oauthEntry.health === "missing" || oauthEntry.health === "expired") &&
                            spec.oauth.linkHref &&
                            spec.oauth.linkLabel && (
                              <ExternalLinkHint label={spec.oauth.linkLabel} href={spec.oauth.linkHref} />
                            )}
                          {(!oauthEntry || oauthEntry.health === "missing" || oauthEntry.health === "expired") &&
                            canOAuth && (
                              <button
                                type="button"
                                onClick={() => onLogin(agent.name)}
                                className="inline-flex h-8 items-center rounded-[2px] border border-line-2 bg-bg px-3.5 text-[12.5px] font-medium text-ink hover:border-line-strong hover:bg-surface-2"
                              >
                                Sign in
                              </button>
                            )}
                          {canSwitch && oauthEntry && oauthEntry.health !== "missing" && (
                            <UseCredentialButton
                              entry={oauthEntry}
                              disabled={switching}
                              onUse={() => void switchAuth(agent.name, "sign-in")}
                            />
                          )}
                          {accountMenu && oauthEntry ? (
                            <AccountMenu
                              agent={agent.name}
                              label={spec.oauth.label}
                              accounts={[oauthEntry, ...otherSignIns]}
                              disabled={switching}
                              removing={removing}
                              onUse={(account) => void switchAuth(agent.name, "sign-in", account)}
                              onAdd={() => onLogin(agent.name)}
                              onRemove={onRemove}
                            />
                          ) : (
                            oauthEntry &&
                            oauthEntry.health !== "missing" && (
                              <RemoveIconButton
                                entry={oauthEntry}
                                removing={removing === oauthEntry.name}
                                onRemove={onRemove}
                              />
                            )
                          )}
                        </div>
                      </div>
                    )}

                    {/* Sign-ins to the agent's other accounts */}
                    {spec.oauth &&
                      !accountMenu &&
                      otherSignIns.map((entry) => (
                        <div
                          key={`account:${entry.account ?? ""}`}
                          className="flex flex-wrap items-center justify-between gap-3 bg-surface px-5 py-2"
                        >
                          <div className="flex min-w-0 items-center gap-2.5">
                            <span className="text-[13.5px] text-ink">{spec.oauth?.label}</span>
                            <ActiveMeta entry={entry} requests={0} />
                          </div>
                          <div className="flex items-center gap-3">
                            {entry.account && (
                              <UseCredentialButton
                                entry={entry}
                                label="Use this account"
                                disabled={switching}
                                onUse={() => void switchAuth(agent.name, "sign-in", entry.account)}
                              />
                            )}
                            <RemoveIconButton entry={entry} removing={removing === entry.name} onRemove={onRemove} />
                          </div>
                        </div>
                      ))}

                    {/* Multi-provider simultaneous API key slots (opencode, pi) */}
                    {slotRows.map(({ row, entry }) => (
                      <div
                        key={row.slot}
                        className={`flex flex-wrap items-center justify-between gap-3 px-5 py-2 ${
                          entry && isHealthy(entry) ? "bg-accent-bg" : "bg-surface"
                        }`}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <span className="text-[13.5px] text-ink">{row.label}</span>
                          {entry && (
                            <ActiveMeta entry={entry} requests={requestCount(usage, entry.name)} />
                          )}
                        </div>
                        <div className="flex items-center gap-3">
                          {!entry && <ExternalLinkHint label={row.linkLabel} href={row.linkHref} />}
                          {entry ? (
                            <RemoveIconButton
                              entry={entry}
                              removing={removing === entry.name}
                              onRemove={onRemove}
                            />
                          ) : (
                            <InlineKeyInput
                              label={row.label}
                              seal={sealKey(`${agent.name}:${row.slot}`)}
                              onSealed={onSealed}
                            />
                          )}
                        </div>
                      </div>
                    ))}

                    {/* Direct API key row (single-provider agents) */}
                    {spec.apiKey && (
                      <div
                        className={`flex flex-wrap items-center justify-between gap-3 px-5 py-2 ${
                          apiKeyEntry && (canSwitch ? apiKeyEntry.active : isHealthy(apiKeyEntry)) ? "bg-accent-bg" : "bg-surface"
                        }`}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <span className="text-[13.5px] text-ink">{spec.apiKey.label}</span>
                          {apiKeyEntry && (
                            <ActiveMeta entry={apiKeyEntry} requests={requestCount(usage, apiKeyEntry.name)} />
                          )}
                        </div>
                        <div className="flex items-center gap-3">
                          {canSwitch && apiKeyEntry && (
                            <UseCredentialButton
                              entry={apiKeyEntry}
                              disabled={switching}
                              onUse={() => void switchAuth(agent.name, "api-key")}
                            />
                          )}
                          {!apiKeyEntry && spec.apiKey.linkHref && (
                            <ExternalLinkHint label={spec.apiKey.linkLabel} href={spec.apiKey.linkHref} />
                          )}
                          {apiKeyEntry ? (
                            <RemoveIconButton
                              entry={apiKeyEntry}
                              removing={removing === apiKeyEntry.name}
                              onRemove={onRemove}
                            />
                          ) : (
                            <InlineKeyInput label={spec.apiKey.label} seal={sealKey(agent.name)} onSealed={onSealed} />
                          )}
                        </div>
                      </div>
                    )}

                    {/* Compatible custom provider presets */}
                    {presetRows.map(({ preset, entry }) => (
                      <div
                        key={preset.name}
                        className={`flex flex-wrap items-center justify-between gap-3 px-5 py-2 ${
                          entry && isHealthy(entry) ? "bg-accent-bg" : "bg-surface"
                        }`}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <span className="text-[13.5px] text-ink">{preset.label}</span>
                          {entry && (
                            <ActiveMeta entry={entry} requests={requestCount(usage, entry.name)} />
                          )}
                        </div>
                        <div className="flex items-center gap-3">
                          {!entry && <ExternalLinkHint label={preset.linkLabel} href={preset.linkHref} />}
                          {entry ? (
                            <RemoveIconButton
                              entry={entry}
                              removing={removing === entry.name}
                              onRemove={onRemove}
                            />
                          ) : (
                            <InlineKeyInput label={`${preset.label} key`} seal={sealPreset(preset)} onSealed={onSealed} />
                          )}
                        </div>
                      </div>
                    ))}

                    {/* Any other user-sealed custom providers compatible with this agent */}
                    {extraProviders.map((entry) => (
                      <div
                        key={entry.name}
                        className={`flex flex-wrap items-center justify-between gap-3 px-5 py-2 ${
                          isHealthy(entry) ? "bg-accent-bg" : "bg-surface"
                        }`}
                      >
                        <div className="flex min-w-0 items-center gap-2.5">
                          <span className="font-mono text-[13px] text-ink">{providerShortName(entry)}</span>
                          {entry.base_url && (
                            <span className="truncate font-mono text-[11.5px] text-ink-3">{entry.base_url}</span>
                          )}
                          <ActiveMeta entry={entry} requests={requestCount(usage, entry.name)} />
                        </div>
                        <RemoveIconButton
                          entry={entry}
                          removing={removing === entry.name}
                          onRemove={onRemove}
                        />
                      </div>
                    ))}
                  </div>

                  <AgentDefaults
                    agent={agent}
                    modelLists={modelLists}
                    onSetDefaultModel={onSetDefaultModel}
                  />
                </div>
              )}
            </div>
          );
        })}
      </div>

      {/* Logins that aren't an agent's */}
      {otherEntries.length > 0 && (
        <div className="divide-y divide-line overflow-hidden rounded-[2px] border border-line bg-surface">
          {otherEntries.map((entry) => (
            <div
              key={entry.name}
              className="flex flex-wrap items-center justify-between gap-3 px-5 py-2 hover:bg-surface-2"
            >
              <div className="flex min-w-0 items-center gap-2.5">
                <span className="font-mono text-[13px] font-medium text-ink">{entry.name}</span>
                <span className={`h-2 w-2 shrink-0 rounded-full ${healthDotClass(entry.health)}`} />
                <ActiveMeta entry={entry} requests={requestCount(usage, entry.name)} />
              </div>
              <RemoveIconButton
                entry={entry}
                removing={removing === entry.name}
                onRemove={onRemove}
              />
            </div>
          ))}
        </div>
      )}

      {/* Custom providers */}
      <div className="overflow-hidden rounded-[2px] border border-line bg-surface">
        <div className="flex min-h-[48px] flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-2">
          <div>
            <span className="text-[12.5px] font-medium text-ink">Custom providers</span>
            <span className="ml-2 text-[12px] text-ink-3">Extra model endpoints</span>
          </div>
          <button
            type="button"
            onClick={() => onAddProvider()}
            className="inline-flex h-8 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
          >
            <Plus className="h-5 w-5" />
            Custom provider
          </button>
        </div>
        <div className="divide-y divide-line">
          {providerEntries.length === 0 ? (
            <div className="px-5 py-2 text-[12.5px] text-ink-3">No custom providers configured.</div>
          ) : (
            providerEntries.map((entry) => (
              <div
                key={entry.name}
                className="flex flex-wrap items-center justify-between gap-3 px-5 py-2 hover:bg-surface-2"
              >
                <div className="flex min-w-0 items-center gap-2.5">
                  <span className="font-mono text-[13px] font-medium text-ink">
                    {providerShortName(entry)}
                  </span>
                  <span className={`h-2 w-2 shrink-0 rounded-full ${healthDotClass(entry.health)}`} />
                  {entry.base_url && (
                    <span className="truncate font-mono text-[11.5px] text-ink-3">{entry.base_url}</span>
                  )}
                  <ActiveMeta entry={entry} requests={requestCount(usage, entry.name)} />
                </div>
                <RemoveIconButton
                  entry={entry}
                  removing={removing === entry.name}
                  onRemove={onRemove}
                />
              </div>
            ))
          )}
        </div>
      </div>
    </div>
  );
}
