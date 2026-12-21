import { useCallback, useEffect, useMemo, useState } from "react";
import {
  PixelCheck as Check,
  PixelLock as Lock,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelTrash as Trash2,
} from "./PixelIcons";
import {
  api,
  type FoundMCPServer,
  type SharedMCPServer,
  errText,
} from "../lib/api";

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

export function MCPServersCards() {
  const [servers, setServers] = useState<SharedMCPServer[]>([]);
  const [found, setFound] = useState<FoundMCPServer[]>([]);
  const [agentFilter, setAgentFilter] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [adding, setAdding] = useState(false);

  const [name, setName] = useState("");
  const [transport, setTransport] = useState<"http" | "sse" | "stdio">("http");
  const [url, setUrl] = useState("");
  const [command, setCommand] = useState("");
  const [args, setArgs] = useState("");
  const [project, setProject] = useState("");
  const [secretsText, setSecretsText] = useState("");

  const load = useCallback(async () => {
    try {
      const [sRes, fRes] = await Promise.all([
        api.listMCPServers(),
        api.listFoundMCPServers(),
      ]);
      setServers(sRes.servers ?? []);
      setFound(fRes.servers ?? []);
      setError(null);
    } catch (err) {
      setError(errText(err, "Failed to load MCP servers"));
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const agentOptions = useMemo(() => {
    const set = new Set<string>();
    for (const s of found) set.add(s.agent);
    return Array.from(set).sort();
  }, [found]);

  const visibleFound = useMemo(
    () => (agentFilter ? found.filter((s) => s.agent === agentFilter) : found),
    [found, agentFilter],
  );

  async function saveServer(e: React.FormEvent) {
    e.preventDefault();
    setBusy("save");
    setError(null);
    try {
      const body: Parameters<typeof api.putMCPServer>[1] = { transport };
      const proj = project.trim();
      if (proj) body.project = proj;
      if (transport === "stdio") {
        body.command = command.trim();
        if (args.trim()) body.args = args.trim().split(/\s+/);
        const env = parseLines(secretsText);
        if (env) body.env = env;
      } else {
        body.url = url.trim();
        const headers = parseLines(secretsText);
        if (headers) body.headers = headers;
      }
      await api.putMCPServer(name.trim(), body);
      setAdding(false);
      setName("");
      setUrl("");
      setCommand("");
      setArgs("");
      setProject("");
      setSecretsText("");
      await load();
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
      await api.deleteMCPServer(serverName);
      await load();
    } catch (err) {
      setError(errText(err, "Failed to delete MCP server"));
    } finally {
      setBusy(null);
    }
  }

  async function promote(item: FoundMCPServer) {
    setBusy(`add:${item.agent}:${item.name}`);
    setError(null);
    setNotice(null);
    try {
      const res = await api.promoteFoundMCPServer({
        agent: item.agent,
        name: item.name,
        file: item.file,
      });
      if (res.oauth_hint && res.server.url) {
        setNotice(
          `Added ${res.server.name}. Sign in with: hutch mcp login ${res.server.url} --name ${res.server.name}`,
        );
      }
      await load();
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
      {notice && (
        <div className="rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 font-mono text-ui-meta text-ink">
          {notice}
        </div>
      )}

      <section className="rounded-[2px] border border-line bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
          <span className="font-mono text-ui-body font-medium">MCP servers</span>
          <button
            type="button"
            onClick={() => setAdding((v) => !v)}
            className="inline-flex ui-button items-center gap-1.5 border border-line-2 px-3 text-ui-meta text-ink hover:border-line-strong hover:bg-surface-2"
          >
            <Plus className="h-4 w-4" />
            Add server
          </button>
        </div>

        {adding && (
          <form onSubmit={(e) => void saveServer(e)} className="grid gap-3 border-b border-line bg-surface-2 p-5 sm:grid-cols-2">
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>Name</span>
              <input
                required
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="linear"
                className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
              />
            </label>
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>Transport</span>
              <select
                value={transport}
                onChange={(e) => setTransport(e.target.value as "http" | "sse" | "stdio")}
                className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
              >
                <option value="http">HTTP</option>
                <option value="sse">SSE</option>
                <option value="stdio">stdio</option>
              </select>
            </label>
            {transport === "stdio" ? (
              <>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Command</span>
                  <input
                    required
                    value={command}
                    onChange={(e) => setCommand(e.target.value)}
                    placeholder="npx"
                    className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
                  />
                </label>
                <label className="space-y-1 text-ui-meta text-ink-2">
                  <span>Args</span>
                  <input
                    value={args}
                    onChange={(e) => setArgs(e.target.value)}
                    placeholder="-y @modelcontextprotocol/server-filesystem /tmp"
                    className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
                  />
                </label>
              </>
            ) : (
              <label className="space-y-1 text-ui-meta text-ink-2 sm:col-span-2">
                <span>URL</span>
                <input
                  required
                  value={url}
                  onChange={(e) => setUrl(e.target.value)}
                  placeholder="https://mcp.example.com/mcp"
                  className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
                />
              </label>
            )}
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>Project (optional)</span>
              <input
                value={project}
                onChange={(e) => setProject(e.target.value)}
                placeholder="all projects"
                className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-body text-ink"
              />
            </label>
            <label className="space-y-1 text-ui-meta text-ink-2">
              <span>{transport === "stdio" ? "Env vars (KEY=VALUE per line)" : "Headers (KEY=VALUE per line)"}</span>
              <textarea
                rows={2}
                value={secretsText}
                onChange={(e) => setSecretsText(e.target.value)}
                placeholder={transport === "stdio" ? "API_KEY=..." : "Authorization=Bearer ..."}
                className="w-full rounded-[2px] border border-line-2 bg-bg px-3 py-2 font-mono text-ui-meta text-ink"
              />
            </label>
            <div className="flex items-center gap-2 sm:col-span-2">
              <button
                type="submit"
                disabled={busy === "save"}
                className="inline-flex ui-button items-center border border-accent-line bg-accent px-4 text-ui-meta text-bg disabled:opacity-60"
              >
                Save server
              </button>
              <button
                type="button"
                onClick={() => setAdding(false)}
                className="inline-flex ui-button items-center border border-line-2 px-4 text-ui-meta text-ink-2 hover:text-ink"
              >
                Cancel
              </button>
            </div>
          </form>
        )}

        {servers.length === 0 ? (
          <p className="px-5 py-4 text-ui-body text-ink-3">
            No shared MCP servers yet. Add one here or promote one found in your agents below.
          </p>
        ) : (
          <ul className="divide-y divide-line">
            {servers.map((s) => (
              <li key={s.name} className="flex flex-wrap items-center gap-3 px-5 py-3">
                <Plug className="h-5 w-5 shrink-0 text-ink-3" />
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-ui-body text-ink">{s.name}</span>
                    <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-meta text-ink-3">
                      {s.transport}
                    </span>
                    {s.project && (
                      <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">
                        {s.project}
                      </span>
                    )}
                    {s.sign_in && (
                      <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">
                        OAuth · {s.sign_in.health}
                      </span>
                    )}
                  </div>
                  <div className="truncate font-mono text-ui-meta text-ink-3">{summary(s)}</div>
                  {((s.header_names?.length ?? 0) > 0 || (s.env_names?.length ?? 0) > 0) && (
                    <div className="mt-0.5 inline-flex items-center gap-1 font-mono text-ui-meta text-ink-2">
                      <Lock className="h-4 w-4" />
                      {[...(s.header_names ?? []), ...(s.env_names ?? [])].join(", ")} sealed
                    </div>
                  )}
                </div>
                <button
                  type="button"
                  disabled={busy === `rm:${s.name}`}
                  onClick={() => void removeServer(s.name)}
                  aria-label={`Remove ${s.name}`}
                  className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] border border-line-2 text-ink-3 hover:border-err-line hover:text-err disabled:opacity-60"
                >
                  <Trash2 className="h-4 w-4" />
                </button>
              </li>
            ))}
          </ul>
        )}
      </section>

      <section className="rounded-[2px] border border-line bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
          <span className="font-mono text-ui-body font-medium">Found in your agents</span>
          <select
            aria-label="Filter found servers by agent"
            value={agentFilter}
            onChange={(e) => setAgentFilter(e.target.value)}
            className="rounded-[2px] border border-line-2 bg-bg px-2.5 py-1 font-mono text-ui-meta text-ink"
          >
            <option value="">All agents</option>
            {agentOptions.map((a) => (
              <option key={a} value={a}>
                {a}
              </option>
            ))}
          </select>
        </div>

        {visibleFound.length === 0 ? (
          <p className="px-5 py-4 text-ui-body text-ink-3">
            No MCP servers found in synced agent configs.
          </p>
        ) : (
          <ul className="divide-y divide-line">
            {visibleFound.map((s) => (
              <li key={`${s.agent}:${s.file}:${s.name}`} className="flex flex-wrap items-center gap-3 px-5 py-3">
                <Plug className="h-5 w-5 shrink-0 text-ink-3" />
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="font-mono text-ui-body text-ink">{s.name}</span>
                    <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-meta text-ink-2">
                      {s.agent}
                    </span>
                    {s.oauth && (
                      <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-meta text-ink-3">
                        OAuth
                      </span>
                    )}
                  </div>
                  <div className="truncate font-mono text-ui-meta text-ink-3">{summary(s)}</div>
                </div>
                {s.added ? (
                  <span className="inline-flex items-center gap-1 font-mono text-ui-meta text-ink-2">
                    <Check className="h-4 w-4" />
                    Added
                  </span>
                ) : (
                  <button
                    type="button"
                    disabled={busy === `add:${s.agent}:${s.name}`}
                    onClick={() => void promote(s)}
                    className="inline-flex ui-button items-center gap-1 border border-line-2 px-3 text-ui-meta text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-60"
                  >
                    <Plus className="h-4 w-4" />
                    Add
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
