import { useCallback, useEffect, useMemo, useState } from "react";
import {
  AgentIcon,
  PixelCheck as Check,
  PixelPencil as Edit,
  PixelLock as Lock,
  PixelLogOut as LogOut,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelTrash as Trash2,
} from "./PixelIcons";
import {
  api,
  type FoundMCPServer,
  type MCPOAuthStart,
  type SharedMCPServer,
  errText,
} from "../lib/api";
import { type FoundMCPGroup, groupFoundMCPServers, joinArgs, splitArgs } from "../lib/mcp";
import { SkeletonLine, SkeletonList } from "./Loading";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { agentLabel } from "./ConsoleDrawer";

export const MCP_OAUTH_SESSION_KEY = "hutch.mcpOAuthSession";

function summary(s: { url?: string; command?: string; args?: string[] }) {
  if (s.url) return s.url;
  if (s.command) return [s.command, ...(s.args ?? [])].join(" ");
  return "";
}

function parseLines(raw: string): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  for (const line of raw.split("\n")) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const eq = trimmed.indexOf("=");
    if (eq <= 0) continue;
    out[trimmed.slice(0, eq).trim()] = trimmed.slice(eq + 1).trim();
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function parseList(raw: string): string[] | undefined {
  const out = raw
    .split(/[,\n]+/)
    .map((s) => s.trim())
    .filter(Boolean);
  return out.length > 0 ? out : undefined;
}

const inputCls = "ui-input w-full";

export function MCPServersCards({ profile }: { profile: string }) {
  const [servers, setServers] = useState<SharedMCPServer[]>([]);
  const [found, setFound] = useState<FoundMCPServer[]>([]);
  const [agentFilter, setAgentFilter] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [loaded, setLoaded] = useState(false);
  const [busy, setBusy] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<SharedMCPServer | null>(null);

  const [name, setName] = useState("");
  const [transport, setTransport] = useState<"http" | "sse" | "stdio">("http");
  const [url, setUrl] = useState("");
  const [command, setCommand] = useState("");
  const [args, setArgs] = useState("");
  const [environment, setEnvironment] = useState("");
  const [environments, setEnvironments] = useState<Array<{ id: string; slug: string }>>([]);
  const [secretsText, setSecretsText] = useState("");
  const [keyHostsText, setKeyHostsText] = useState("");
  const [keyHeadersText, setKeyHeadersText] = useState("");
  const [clientID, setClientID] = useState("");
  const [clientSecret, setClientSecret] = useState("");
  const [pasteStart, setPasteStart] = useState<MCPOAuthStart | null>(null);
  const [callbackURL, setCallbackURL] = useState("");

  function openForm(s: SharedMCPServer | null) {
    setEditing(s);
    setName(s?.name ?? "");
    setTransport(s?.transport ?? "http");
    setUrl(s?.url ?? "");
    setCommand(s?.command ?? "");
    setArgs(joinArgs(s?.args ?? []));
    setEnvironment(s?.environment ?? "");
    // Secrets are write-only: list the saved names, and a blank value keeps the saved one.
    setSecretsText([...(s?.header_names ?? []), ...(s?.env_names ?? [])].map((n) => `${n}=`).join("\n"));
    setKeyHostsText((s?.key_hosts ?? []).join(", "));
    setKeyHeadersText((s?.key_headers ?? []).join(", "));
    setClientID("");
    setClientSecret("");
    setAdding(true);
  }

  const load = useCallback(async () => {
    try {
      const [sRes, fRes] = await Promise.all([api.listMCPServers(profile), api.listFoundMCPServers(profile)]);
      setServers(sRes.servers);
      setFound(fRes.servers);
      setError(null);
    } catch (err) {
      setError(errText(err, "Failed to load MCP servers"));
    } finally {
      setLoaded(true);
    }
  }, [profile]);

  useEffect(() => {
    setLoaded(false);
    void load();
  }, [load]);

  useEffect(() => {
    if (!adding) return;
    api.listEnvironments().then(
      (ps) => {
        setEnvironments(ps.sort((a, b) => a.slug.localeCompare(b.slug)));
        // Servers saved before environments were resolved to IDs hold a slug.
        setEnvironment((cur) => ps.find((p) => p.slug === cur)?.id ?? cur);
      },
      () => setEnvironments([]),
    );
  }, [adding]);

  const agentOptions = useMemo(() => [...new Set(found.map((s) => s.agent))].sort(), [found]);
  const visibleFound = useMemo(() => {
    const groups = groupFoundMCPServers(found);
    return agentFilter ? groups.filter((g) => g.agents.includes(agentFilter)) : groups;
  }, [found, agentFilter]);

  async function startSignIn(
    targetURL: string,
    serverName: string,
    profile = "",
    opts?: { clientID?: string; clientSecret?: string },
  ) {
    setBusy(`signin:${serverName}`);
    setError(null);
    const cid = opts?.clientID?.trim() ?? "";
    const csec = opts?.clientSecret?.trim() ?? "";
    try {
      const redirect = `${window.location.origin}/mcp/callback`;
      const body: Parameters<typeof api.startMCPOAuth>[0] = {
        url: targetURL,
        name: serverName,
        ...(profile ? { profile } : {}),
        ...(cid ? { client_id: cid, ...(csec ? { client_secret: csec } : {}) } : { redirect_uri: redirect }),
      };
      const res = await api.startMCPOAuth(body);
      // A pre-registered client, or a server that refused this redirect, finishes by paste-back.
      if (res.redirect_uri !== redirect) {
        setPasteStart(res);
        setCallbackURL("");
        return;
      }
      sessionStorage.setItem(MCP_OAUTH_SESSION_KEY, JSON.stringify({ session_id: res.session_id, name: res.name }));
      window.location.assign(res.authorize_url);
    } catch (err) {
      setError(errText(err, "Could not start MCP sign-in"));
    } finally {
      setBusy(null);
    }
  }

  async function completePaste(e: React.SubmitEvent) {
    e.preventDefault();
    if (!pasteStart) return;
    setBusy("paste");
    setError(null);
    try {
      await api.completeMCPOAuth(pasteStart.session_id, callbackURL.trim());
      setPasteStart(null);
      setCallbackURL("");
      await load();
    } catch (err) {
      setError(errText(err, "Could not complete MCP sign-in"));
    } finally {
      setBusy(null);
    }
  }

  async function saveServer(e: React.SubmitEvent) {
    e.preventDefault();
    setBusy("save");
    setError(null);
    try {
      const body: Parameters<typeof api.putMCPServer>[1] = { transport, profile };
      if (environment.trim()) body.environment = environment.trim();
      // An edit always sends the lists, so removing a line removes it from the server.
      const secrets = parseLines(secretsText) ?? (editing ? {} : undefined);
      if (transport === "stdio") {
        body.command = command.trim();
        if (args.trim()) body.args = splitArgs(args);
        if (secrets) body.env = secrets;
        const kh = parseList(keyHostsText) ?? (editing ? [] : undefined);
        if (kh) body.key_hosts = kh;
        const khdr = parseList(keyHeadersText) ?? (editing ? [] : undefined);
        if (khdr) body.key_headers = khdr;
      } else {
        body.url = url.trim();
        if (secrets) body.headers = secrets;
      }
      const saved = await api.putMCPServer(name.trim(), body);
      const cid = clientID.trim();
      const csec = clientSecret.trim();
      setAdding(false);
      await load();
      if (!editing && saved.transport !== "stdio" && saved.url && !secrets) {
        await startSignIn(saved.url, saved.name, saved.profile, { clientID: cid, clientSecret: csec });
      }
    } catch (err) {
      setError(errText(err, "Failed to save MCP server"));
    } finally {
      setBusy(null);
    }
  }

  async function removeServer(serverName: string) {
    setBusy(`rm:${serverName}`);
    setError(null);
    try {
      await api.deleteMCPServer(serverName, profile);
      await load();
    } catch (err) {
      setError(errText(err, "Failed to delete MCP server"));
    } finally {
      setBusy(null);
    }
  }

  async function signOut(s: SharedMCPServer) {
    if (!window.confirm(`Sign out of MCP server ${s.name}?`)) return;
    setBusy(`signout:${s.name}`);
    setError(null);
    try {
      await api.logoutMCPOAuth(s.name, s.profile);
      await load();
    } catch (err) {
      setError(errText(err, "Failed to sign out"));
    } finally {
      setBusy(null);
    }
  }

  async function promote(group: FoundMCPGroup) {
    const item = group.server;
    setBusy(`add:${group.key}`);
    setError(null);
    try {
      const res = await api.promoteFoundMCPServer({ profile, agent: item.agent, name: item.name, file: item.file });
      await load();
      if (res.oauth_hint && res.server.url) {
        await startSignIn(res.server.url, res.server.name, res.server.profile);
      }
    } catch (err) {
      setError(errText(err, "Failed to add MCP server"));
    } finally {
      setBusy(null);
    }
  }

  return (
    <div className="space-y-6">
      {error && (
        <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body text-err">
          {error}
        </div>
      )}

      {pasteStart && (
        <form onSubmit={(e) => void completePaste(e)} className="space-y-2 rounded-[2px] bg-surface px-5 py-3">
          <div className="text-ui-meta text-ink-2">
            <span className="font-mono text-ink">{pasteStart.name}</span> only accepts a redirect to this computer. Open sign-in and approve. The browser then shows a connection error; paste its address here:
          </div>
          <a href={pasteStart.authorize_url} target="_blank" rel="noreferrer" className="inline-block text-ui-meta text-accent underline">
            Open sign-in for {pasteStart.name} ↗
          </a>
          <div className="flex flex-wrap items-center gap-2">
            <input
              required
              type="text"
              placeholder={`${pasteStart.redirect_uri}?code=...`}
              value={callbackURL}
              onChange={(e) => setCallbackURL(e.target.value)}
              className="ui-input min-w-[240px] flex-1"
            />
            <button type="submit" disabled={busy === "paste"} className="ui-button-primary px-3.5">
              {busy === "paste" ? "Finishing…" : "Finish"}
            </button>
            <button type="button" onClick={() => setPasteStart(null)} className="ui-button-secondary bg-bg px-3">
              Cancel
            </button>
          </div>
        </form>
      )}

      <section className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          {!loaded ? (
            <>
              <SkeletonLine width="96px" className="h-[14px]" />
              <SkeletonLine width="116px" className="h-11" />
            </>
          ) : (
            <>
              <h2 className="text-ui-section font-medium">MCP servers</h2>
              <button
                type="button"
                onClick={() => openForm(null)}
                aria-label="Add server"
                title="Add server"
                className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
              >
                <Plus className="h-6 w-6" />
              </button>
            </>
          )}
        </div>

        {adding && (
          <ModalFrame
          title={editing ? "Edit MCP server" : "Add MCP server"}
          footerHint={`hutch mcp add ${editing?.name ?? "<name>"} ${transport === "stdio" ? "--command <command>" : "--url <url>"} --profile ${profile}`}
          onClose={() => setAdding(false)}
        >
          <form onSubmit={(e) => void saveServer(e)} className="grid gap-3 sm:grid-cols-2">
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>Name</span>
              <input required disabled={!!editing} value={name} onChange={(e) => setName(e.target.value)} placeholder="linear" className={`${inputCls} disabled:opacity-60`} />
            </label>
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>Transport</span>
              <PixelSelect
                ariaLabel="Transport"
                value={transport}
                onChange={setTransport}
                options={[
                  { value: "http", label: "HTTP" },
                  { value: "sse", label: "SSE" },
                  { value: "stdio", label: "stdio" },
                ]}
              />
            </label>
            {transport === "stdio" ? (
              <>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Command</span>
                  <input required value={command} onChange={(e) => setCommand(e.target.value)} placeholder="npx" className={inputCls} />
                </label>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Args</span>
                  <input value={args} onChange={(e) => setArgs(e.target.value)} placeholder="-y @modelcontextprotocol/server-filesystem /tmp" className={inputCls} />
                </label>
              </>
            ) : (
              <label className="space-y-1 text-ui-meta text-ink-2 sm:col-span-2">
                <span>URL</span>
                <input required value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://mcp.example.com/mcp" className={inputCls} />
                {editing?.sign_in && url.trim() !== editing.url && (
                  <span className="block text-ink-3">A new URL needs signing in again after you save.</span>
                )}
              </label>
            )}
            <label className="space-y-1 text-ui-meta text-ink-2 sm:col-span-2">
              <span>Environment</span>
              <PixelSelect
                ariaLabel="Environment"
                value={environment}
                onChange={setEnvironment}
                options={[{ value: "", label: "All environments" }, ...environments.map((p) => ({ value: p.id, label: p.slug }))]}
              />
            </label>
            <label className="space-y-1 text-ui-meta text-ink-2 sm:col-span-2">
              <span>
                {transport === "stdio" ? "Env vars (KEY=VALUE per line)" : "Headers (leave blank for OAuth)"}
                {editing && " · a blank value keeps the saved one"}
              </span>
              <textarea
                rows={2}
                value={secretsText}
                onChange={(e) => setSecretsText(e.target.value)}
                placeholder={transport === "stdio" ? "API_KEY=..." : "Authorization=Bearer ..."}
                className="ui-textarea w-full"
              />
            </label>
            {transport === "stdio" && (
              <>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Key hosts (optional, comma-separated)</span>
                  <input value={keyHostsText} onChange={(e) => setKeyHostsText(e.target.value)} placeholder="api.search.brave.com" className={inputCls} />
                </label>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Key header (optional, comma-separated)</span>
                  <input value={keyHeadersText} onChange={(e) => setKeyHeadersText(e.target.value)} placeholder="X-Subscription-Token" className={inputCls} />
                </label>
              </>
            )}
            {transport !== "stdio" && !editing && (
              <>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Client ID (optional)</span>
                  <input value={clientID} onChange={(e) => setClientID(e.target.value)} placeholder="pre-registered, signs in by paste-back" className={inputCls} />
                </label>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Client secret (optional)</span>
                  <input type="password" value={clientSecret} onChange={(e) => setClientSecret(e.target.value)} placeholder="optional secret" className={inputCls} />
                </label>
              </>
            )}
            <div className="flex items-center gap-2 pt-2 sm:col-span-2">
              <button type="submit" disabled={busy === "save"} className="ui-button-primary px-4 disabled:opacity-60">
                Save server
              </button>
              <button type="button" onClick={() => setAdding(false)} className="ui-button-secondary px-4">
                Cancel
              </button>
            </div>
          </form>
          </ModalFrame>
        )}

        {!loaded ? (
          <SkeletonList rows={2} />
        ) : servers.length === 0 ? (
          <p className="px-5 py-4 text-ui-body text-ink-3">
            No shared MCP servers yet. Add one here or promote one found in your agents below.
          </p>
        ) : (
          <ul className="divide-y-2 divide-bg">
            {servers.map((s) => {
              const health = s.sign_in?.health;
              const bad = health === "expired" || health === "revoked";
              const remote = s.transport !== "stdio" && !!s.url;
              return (
                <li key={s.name} className="flex flex-wrap items-center gap-3 px-5 py-3 transition-colors hover:bg-surface-2">
                  <Plug className="h-6 w-6 shrink-0 text-ink-3" />
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="font-mono text-ui-body text-ink">{s.name}</span>
                      <span className="rounded-[2px] border border-line-2 bg-bg px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">
                        {s.transport}
                      </span>
                      {s.environment && (
                        <span className="rounded-[2px] border border-line-2 bg-bg px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">
                          {environments.find((p) => p.id === s.environment)?.slug ?? s.environment}
                        </span>
                      )}
                      {s.sign_in && (
                        <span className={`rounded-[2px] border bg-bg px-1.5 py-0.5 font-mono text-ui-meta ${bad ? "border-err-line text-err" : "border-line-2 text-ink-2"}`}>
                          OAuth · {health === "revoked" ? "sign in again" : health}
                        </span>
                      )}
                    </div>
                    <div className="truncate font-mono text-ui-meta text-ink-3">{summary(s)}</div>
                    {((s.header_names?.length ?? 0) > 0 || (s.env_names?.length ?? 0) > 0) && (
                      <div className="mt-0.5 inline-flex flex-wrap items-center gap-1 font-mono text-ui-meta text-ink-2">
                        <Lock className="h-4 w-4" />
                        <span>{[...(s.header_names ?? []), ...(s.env_names ?? [])].join(", ")} sealed</span>
                        {(s.key_hosts?.length ?? 0) > 0 && (
                          <span className="text-ink-3">→ {s.key_hosts?.join(", ")}</span>
                        )}
                        {(s.key_headers?.length ?? 0) > 0 && (
                          <span className="text-ink-3">({s.key_headers?.join(", ")})</span>
                        )}
                      </div>
                    )}
                  </div>
                  {remote && (!s.sign_in || bad) && s.url && (
                    <button
                      type="button"
                      disabled={busy === `signin:${s.name}`}
                      onClick={() => void startSignIn(s.url ?? "", s.name, s.profile)}
                      className="ui-button-secondary bg-bg px-3"
                    >
                      {busy === `signin:${s.name}` ? "Starting…" : "Sign in"}
                    </button>
                  )}
                  {s.sign_in && (
                    <button
                      type="button"
                      disabled={busy === `signout:${s.name}`}
                      onClick={() => void signOut(s)}
                      aria-label={`Sign out of ${s.name}`}
                      title="Sign out"
                      className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink disabled:opacity-45"
                    >
                      <LogOut className="h-6 w-6" />
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={() => openForm(s)}
                    aria-label={`Edit ${s.name}`}
                    className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
                  >
                    <Edit className="h-6 w-6" />
                  </button>
                  <button
                    type="button"
                    disabled={busy === `rm:${s.name}`}
                    onClick={() => void removeServer(s.name)}
                    aria-label={`Remove ${s.name}`}
                    className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err disabled:opacity-45"
                  >
                    <Trash2 className="h-6 w-6" />
                  </button>
                </li>
              );
            })}
          </ul>
        )}
      </section>

      <section className="rounded-[2px] bg-surface">
        <div className="ui-card-header max-sm:px-3">
          {!loaded ? (
            <>
              <SkeletonLine width="132px" className="h-[14px]" />
              <SkeletonLine width="160px" className="h-11" />
            </>
          ) : (
            <>
              <h2 className="text-ui-section font-medium">Found in your agents</h2>
              <div className="w-36">
                <PixelSelect
                  ariaLabel="Filter found servers by agent"
                  value={agentFilter}
                  onChange={setAgentFilter}
                  options={[{ value: "", label: "All agents" }, ...agentOptions.map((a) => ({ value: a, label: agentLabel(a) }))]}
                />
              </div>
            </>
          )}
        </div>

        {!loaded ? (
          <SkeletonList rows={3} />
        ) : visibleFound.length === 0 ? (
          <p className="px-5 py-4 text-ui-body text-ink-3">No MCP servers found in synced agent configs.</p>
        ) : (
          <ul className="divide-y-2 divide-bg">
            {visibleFound.map((g) => (
              <li key={g.key} className="flex flex-wrap items-center gap-3 px-5 py-3 transition-colors hover:bg-surface-2">
                <Plug className="h-6 w-6 shrink-0 text-ink-3" />
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-ui-body text-ink">{g.server.name}</span>
                    <span className="rounded-[2px] border border-line-2 bg-bg px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">{g.server.transport}</span>
                    {g.oauth && (
                      <span className="rounded-[2px] border border-line-2 bg-bg px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">OAuth</span>
                    )}
                    <span className="inline-flex items-center gap-1.5 font-mono text-ui-meta text-ink">
                      {g.agents.map((agent) => (
                        <AgentIcon key={agent} agent={agent} className="h-4 w-4 shrink-0" />
                      ))}
                      {g.agents.map(agentLabel).join(", ")}
                    </span>
                  </div>
                  <div className="truncate font-mono text-ui-meta text-ink-3">{summary(g.server)}</div>
                  {((g.server.header_names?.length ?? 0) > 0 || (g.server.env_names?.length ?? 0) > 0) && (
                    <div className="mt-0.5 inline-flex items-center gap-1 font-mono text-ui-meta text-ink-2">
                      <Lock className="h-4 w-4" />
                      <span>{[...(g.server.header_names ?? []), ...(g.server.env_names ?? [])].join(", ")} sealed</span>
                    </div>
                  )}
                </div>
                {g.added ? (
                  <span className="inline-flex items-center gap-1 font-mono text-ui-meta text-ink-2">
                    <Check className="h-4 w-4" />
                    Added
                  </span>
                ) : (
                  <button
                    type="button"
                    disabled={busy === `add:${g.key}`}
                    onClick={() => void promote(g)}
                    aria-label={`Add ${g.server.name}`}
                    title={`Add ${g.server.name}`}
                    className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink disabled:opacity-45"
                  >
                    <Plus className="h-6 w-6" />
                  </button>
                )}
              </li>
            ))}
          </ul>
        )}
      </section>
    </div>
  );
}
