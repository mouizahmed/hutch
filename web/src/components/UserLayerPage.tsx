import { useCallback, useEffect, useState } from "react";
import { ModalFrame } from "./Modals";
import {
  PixelClose as X,
  PixelLock as Lock,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelTrash as Trash2,
} from "./PixelIcons";
import {
  api,
  APIError,
  type UserLayerAdapter,
  type UserLayerView,
  errText,
} from "../lib/api";
import { useAction } from "../lib/hooks";
import { SkeletonLine, SkeletonText } from "./Loading";
import { AgentsTabs } from "./AgentsAuthCards";

const field =
  "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
const area =
  "w-full rounded-[2px] border border-line-2 bg-bg px-3.5 py-3 font-mono text-[12.5px] leading-[1.55] text-ink placeholder-ink-3";
const label = "mb-1.5 block text-[11.5px] font-medium text-ink-2";
const smallBtn =
  "inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45";
const dangerBtn =
  "inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-err hover:border-err-line hover:bg-err-bg disabled:opacity-45";
const secondaryBtn =
  "inline-flex h-11 items-center justify-center rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink";
const primaryBtn =
  "inline-flex h-11 items-center justify-center rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45";


function ErrorBox({ error }: { error: string | null }) {
  if (!error) return null;
  return (
    <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12.5px] text-err">
      {error}
    </div>
  );
}

function fmtSize(n: number) {
  return n < 1024
    ? `${n} B`
    : n < 1 << 20
      ? `${(n / 1024).toFixed(1)} KB`
      : `${(n / (1 << 20)).toFixed(1)} MB`;
}

/** One line saying what an MCP server runs or connects to. */
function serverSummary(cfg: Record<string, unknown>) {
  if (typeof cfg.url === "string") return cfg.url;
  if (typeof cfg.command === "string") {
    const args = Array.isArray(cfg.args) ? cfg.args.join(" ") : "";
    return `${cfg.command} ${args}`.trim();
  }
  return "";
}

/**
 * The user layer: the agent config files, MCP servers, git identity and
 * user-setup.sh every new box gets. MCP and gateway secrets are sealed on
 * hutchd as hutch user sync seals them; this page only ever sees their names.
 */
export function UserLayerPage({
  onNotify,
  onTabChange,
}: {
  onNotify: (msg: string) => void;
  onTabChange?: (tab: "credentials" | "config") => void;
}) {
  const [view, setView] = useState<UserLayerView | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [editing, setEditing] = useState<{
    adapter: UserLayerAdapter;
    path?: string | undefined;
  } | null>(null);
  const [mcpEdit, setMCPEdit] = useState<{
    adapter: UserLayerAdapter;
    name?: string | undefined;
  } | null>(null);

  const load = useCallback(async () => {
    setLoading(true);
    try {
      setView(await api.getUserLayer());
      setError(null);
    } catch (err) {
      setError(errText(err, "Failed to load the user layer"));
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const saved = (msg: string) => {
    onNotify(msg);
    void load();
  };

  const removeServer = async (a: UserLayerAdapter, name: string) => {
    if (
      !view ||
      !window.confirm(
        `Remove the MCP server ${name} from ${a.name}? Its sealed secrets go with it.`,
      )
    )
      return;
    try {
      await api.deleteMCPServer(view.version, a.name, name);
      saved(`Removed ${name}`);
    } catch (err) {
      onNotify(errText(err, `Failed to remove ${name}`));
      if (err instanceof APIError && err.status === 409) void load();
    }
  };

  return (
    <div className="w-full space-y-6">
      {editing && view && (
        <FileEditor
          adapter={editing.adapter}
          path={editing.path}
          version={view.version}
          onClose={() => setEditing(null)}
          onSaved={(msg) => {
            setEditing(null);
            saved(msg);
          }}
        />
      )}
      {mcpEdit && view && (
        <MCPServerModal
          adapter={mcpEdit.adapter}
          name={mcpEdit.name}
          version={view.version}
          onClose={() => setMCPEdit(null)}
          onSaved={(msg) => {
            setMCPEdit(null);
            saved(msg);
          }}
        />
      )}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">
            {onTabChange ? "Agents" : "Agent config"}
          </h1>
        </div>
      </div>

      {onTabChange && <AgentsTabs active="config" onChange={onTabChange} />}

      <div className="rounded-[2px] border border-line bg-surface-2 px-5 py-4 text-[13px] text-ink-2">
        <strong className="font-medium text-ink">hutch user sync</strong> on
        your computer replaces all of this with that computer's files. Edits
        here apply to new boxes; secrets in MCP servers and gateway settings are
        sealed on hutchd, and boxes get placeholders.
      </div>

      <ErrorBox error={error} />

      {!view && loading && (
        <div role="status" aria-label="Loading agent config" className="space-y-6">
          <div className="rounded-[2px] border border-line bg-surface">
            <div className="border-b border-line px-5 py-3">
              <SkeletonLine width="110px" className="h-[13px]" />
            </div>
            <div className="grid gap-4 p-5 sm:grid-cols-2">
              <div className="space-y-2">
                <SkeletonLine width="70px" className="h-[11px] opacity-60" />
                <SkeletonLine width="100%" className="h-11" />
              </div>
              <div className="space-y-2">
                <SkeletonLine width="80px" className="h-[11px] opacity-60" />
                <SkeletonLine width="100%" className="h-11" />
              </div>
            </div>
          </div>
          {[0, 1].map((i) => (
            <div key={i} className="rounded-[2px] border border-line bg-surface">
              <div className="flex items-center justify-between border-b border-line px-5 py-3">
                <SkeletonLine width={i === 0 ? "76px" : "62px"} className="h-[13px]" />
                <div className="flex gap-2">
                  <SkeletonLine width="96px" className="h-9" />
                  <SkeletonLine width="64px" className="h-9" />
                </div>
              </div>
              <div className="divide-y divide-line">
                {[0, 1].map((j) => (
                  <div key={j} className="flex items-center justify-between gap-3 px-5 py-3.5">
                    <div className="min-w-0 flex-1 space-y-1.5">
                      <SkeletonLine width={j === 0 ? "180px" : "140px"} className="h-[12px]" />
                      <SkeletonLine width={j === 0 ? "260px" : "210px"} className="h-[11px] opacity-60" />
                    </div>
                    <SkeletonLine width="60px" className="h-9" />
                  </div>
                ))}
              </div>
            </div>
          ))}
        </div>
      )}

      {view && (
        <>
          <IdentityCard view={view} onSaved={saved} onNotify={onNotify} />
          {view.adapters
            .filter((a) => a.sources.length > 0 || a.files.length > 0 || a.mcp)
            .map((a) => (
              <div
                key={a.name}
                className="rounded-[2px] border border-line bg-surface"
              >
                <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
                  <span className="font-mono text-[13px] font-medium">
                    {a.name}
                  </span>
                  <div className="flex flex-wrap gap-2">
                    {a.mcp && (
                      <button
                        type="button"
                        onClick={() => setMCPEdit({ adapter: a })}
                        className={smallBtn}
                      >
                        <Plus className="h-5 w-5" />
                        MCP server
                      </button>
                    )}
                    {a.sources.length > 0 && (
                      <button
                        type="button"
                        onClick={() => setEditing({ adapter: a })}
                        className={smallBtn}
                      >
                        <Plus className="h-5 w-5" />
                        File
                      </button>
                    )}
                  </div>
                </div>
                {a.mcp && a.mcp.servers.length > 0 && (
                  <ul className="divide-y divide-line border-b border-line">
                    {a.mcp.servers.map((s) => (
                      <li
                        key={s.name}
                        className="flex flex-wrap items-center gap-3 px-5 py-3"
                      >
                        <Plug className="h-5 w-5 shrink-0 text-ink-3" />
                        <div className="min-w-0 flex-1">
                          <div className="font-mono text-[12.5px] text-ink">
                            {s.name}
                          </div>
                          <div className="truncate font-mono text-[11.5px] text-ink-3">
                            {serverSummary(s.config)}
                          </div>
                          {s.sealed && s.sealed.length > 0 && (
                            <div className="mt-0.5 inline-flex items-center gap-1 font-mono text-[11.5px] text-ink-2">
                              <Lock className="h-5 w-5" />
                              {s.sealed.join(", ")} sealed
                            </div>
                          )}
                        </div>
                        <div className="flex gap-2">
                          <button
                            type="button"
                            onClick={() =>
                              setMCPEdit({ adapter: a, name: s.name })
                            }
                            className={smallBtn}
                          >
                            Edit
                          </button>
                          <button
                            type="button"
                            onClick={() => void removeServer(a, s.name)}
                            className={dangerBtn}
                            title="Remove"
                          >
                            <Trash2 className="h-5 w-5" />
                          </button>
                        </div>
                      </li>
                    ))}
                  </ul>
                )}
                {a.files.length === 0 ? (
                  <p className="px-5 py-4 text-[12.5px] text-ink-3">
                    No files yet.{" "}
                    {a.sources.length > 0 && (
                      <>
                        Synced from:{" "}
                        <span className="font-mono">
                          {a.sources.join(", ")}
                        </span>
                      </>
                    )}
                  </p>
                ) : (
                  <FileList
                    adapter={a}
                    onOpen={(path) => setEditing({ adapter: a, path })}
                  />
                )}
              </div>
            ))}
        </>
      )}
    </div>
  );
}

type LayerFile = UserLayerAdapter["files"][number];

/** A synced directory with many files starts collapsed: plugin caches run to thousands. */
const OPEN_LIMIT = 12;

/**
 * An adapter's files: single-file sources on their own, files under a synced
 * directory grouped by it.
 */
function FileList({
  adapter,
  onOpen,
}: {
  adapter: UserLayerAdapter;
  onOpen: (path: string) => void;
}) {
  const dirs = adapter.sources
    .filter((src) => src.endsWith("/"))
    .sort((x, y) => y.length - x.length);
  const loose: LayerFile[] = [];
  const groups = new Map<string, LayerFile[]>();
  for (const f of adapter.files) {
    const dir = dirs.find((d) => f.path.startsWith(d));
    if (!dir) loose.push(f);
    else groups.set(dir, [...(groups.get(dir) ?? []), f]);
  }
  const row = (f: LayerFile, label = f.path) => (
    <li key={f.path}>
      <button
        type="button"
        disabled={f.binary}
        onClick={() => onOpen(f.path)}
        className="flex w-full items-center gap-3 px-5 py-2.5 text-left hover:bg-surface-2 disabled:cursor-default disabled:hover:bg-transparent"
      >
        <span className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-ink">
          {label}
        </span>
        {f.kind !== "file" && (
          <span className="font-mono text-[11.5px] text-ink-3">
            {f.kind === "mcp" ? "MCP" : "gateway"}
          </span>
        )}
        <span className="shrink-0 font-mono text-[11.5px] text-ink-3">
          {f.binary ? "binary" : fmtSize(f.size)}
        </span>
      </button>
    </li>
  );
  return (
    <ul className="divide-y divide-line">
      {loose.map((f) => row(f))}
      {[...groups].map(([dir, files]) => (
        <li key={dir}>
          <details open={files.length <= OPEN_LIMIT}>
            <summary className="flex cursor-pointer list-none items-center gap-3 px-5 py-2.5 hover:bg-surface-2">
              <span className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-ink-2">
                {dir}
              </span>
              <span className="shrink-0 font-mono text-[11.5px] text-ink-3">
                {files.length} {files.length === 1 ? "file" : "files"}
              </span>
            </summary>
            <ul className="divide-y divide-line border-t border-line bg-bg/40">
              {files.map((f) => row(f, f.path.slice(dir.length)))}
            </ul>
          </details>
        </li>
      ))}
    </ul>
  );
}

function IdentityCard({
  view,
  onSaved,
  onNotify,
}: {
  view: UserLayerView;
  onSaved: (msg: string) => void;
  onNotify: (msg: string) => void;
}) {
  const [name, setName] = useState(view.git_name);
  const [email, setEmail] = useState(view.git_email);
  const [setup, setSetup] = useState(view.user_setup);
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    setName(view.git_name);
    setEmail(view.git_email);
    setSetup(view.user_setup);
  }, [view.git_name, view.git_email, view.user_setup]);
  const dirty =
    name !== view.git_name ||
    email !== view.git_email ||
    setup !== view.user_setup;

  const save = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    if (!dirty || saving) return;
    setSaving(true);
    try {
      await api.putUserIdentity(view.version, {
        git_name: name,
        git_email: email,
        user_setup: setup,
      });
      onSaved("Saved git identity and user-setup.sh");
    } catch (err) {
      onNotify(errText(err, "Failed to save"));
    } finally {
      setSaving(false);
    }
  };

  return (
    <form
      onSubmit={(e) => void save(e)}
      className="space-y-4 rounded-[2px] border border-line bg-surface px-5 py-4"
      autoComplete="off"
    >
      <div>
        <div className="text-[12.5px] font-medium">Git identity and setup</div>
        <p className="mt-1 text-[11.5px] text-ink-3">
          Git name and email are only for boxes without a GitHub account. Other boxes commit as their
          project's GitHub account, or the main one, whose name and email are under Credentials → GitHub
          accounts.
        </p>
      </div>
      <div className="grid gap-4 sm:grid-cols-2">
        <div>
          <label className={label} htmlFor="ul-name">
            Git name
          </label>
          <input
            id="ul-name"
            value={name}
            onChange={(e) => setName(e.target.value)}
            className={field}
          />
        </div>
        <div>
          <label className={label} htmlFor="ul-email">
            Git email
          </label>
          <input
            id="ul-email"
            value={email}
            onChange={(e) => setEmail(e.target.value)}
            className={field}
            inputMode="email"
          />
        </div>
      </div>
      <div>
        <label className={label} htmlFor="ul-setup">
          user-setup.sh (runs as dev in every new box)
        </label>
        <textarea
          id="ul-setup"
          value={setup}
          onChange={(e) => setSetup(e.target.value)}
          rows={4}
          spellCheck={false}
          placeholder="# e.g. install your dotfiles"
          className={area}
        />
      </div>
      <div className="flex justify-end">
        <button
          type="submit"
          disabled={!dirty || saving}
          className={primaryBtn}
        >
          {saving ? "Saving..." : "Save"}
        </button>
      </div>
    </form>
  );
}

/** Edits one config file, or creates one under the adapter's synced paths. */
function FileEditor({
  adapter,
  path,
  version,
  onClose,
  onSaved,
}: {
  adapter: UserLayerAdapter;
  path?: string | undefined;
  version: number;
  onClose: () => void;
  onSaved: (msg: string) => void;
}) {
  const creating = !path;
  const dirSource = adapter.sources.find((s) => s.endsWith("/"));
  const [target, setTarget] = useState(
    path ?? dirSource ?? adapter.sources.at(0) ?? "~/",
  );
  const [content, setContent] = useState("");
  const [original, setOriginal] = useState("");
  const [sealed, setSealed] = useState<string[]>([]);
  const [kind, setKind] = useState<string>("file");
  const [loading, setLoading] = useState(!creating);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!path) return;
    let live = true;
    api
      .getUserFile(adapter.name, path)
      .then((f) => {
        if (!live) return;
        setContent(f.content);
        setOriginal(f.content);
        setSealed(f.sealed ?? []);
        setKind(f.kind);
      })
      .catch((err: unknown) => live && setError(errText(err, "Failed to load the file")))
      .finally(() => live && setLoading(false));
    return () => {
      live = false;
    };
  }, [adapter.name, path]);

  const save = async () => {
    setBusy(true);
    setError(null);
    try {
      const res = await api.putUserFile(
        version,
        adapter.name,
        target.trim(),
        content,
      );
      onSaved(
        res.notes?.length ? res.notes.join(" ") : `Saved ${target.trim()}`,
      );
    } catch (err) {
      setError(errText(err, "Failed to save"));
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (!path || !window.confirm(`Remove ${path} from what boxes get?`)) return;
    setBusy(true);
    try {
      await api.deleteUserFile(version, adapter.name, path);
      onSaved(`Removed ${path}`);
    } catch (err) {
      setError(errText(err, "Failed to remove"));
      setBusy(false);
    }
  };

  return (
    <div className="fixed inset-0 z-50 flex items-stretch justify-center bg-[var(--scrim)] sm:items-center sm:p-4">
      <div className="flex h-full w-full flex-col border-line-2 bg-surface text-ink sm:h-[88vh] sm:max-w-[900px] sm:rounded-[2px] sm:border">
        <div className="flex items-center justify-between gap-3 border-b border-line px-4 py-3">
          <div className="min-w-0">
            <h2 className="truncate text-[13px] font-semibold">
              {creating ? `New ${adapter.name} file` : path}
            </h2>
            <p className="truncate font-mono text-[11.5px] text-ink-3">
              {adapter.name}
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close"
            className="inline-flex h-9 w-9 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
          >
            <X className="h-5 w-5" />
          </button>
        </div>
        <div className="flex min-h-0 flex-1 flex-col gap-3 px-4 py-3">
          {creating && (
            <div>
              <label className={label} htmlFor="ul-path">
                Path (under {adapter.sources.join(", ")})
              </label>
              <input
                id="ul-path"
                value={target}
                onChange={(e) => setTarget(e.target.value)}
                className={field}
                spellCheck={false}
              />
            </div>
          )}
          {kind === "mcp" && (
            <p className="text-[12px] text-ink-2">
              MCP secrets ({adapter.mcp?.secret_fields.join(", ")}) aren't
              shown. A server keeps its sealed values unless you give it new
              ones here.
            </p>
          )}
          {sealed.length > 0 && (
            <p className="flex items-center gap-1.5 text-[12px] text-ink-2">
              <Lock className="h-5 w-5 shrink-0" />
              Sealed on hutchd and kept unless you set them here:{" "}
              <span className="font-mono">{sealed.join(", ")}</span>
            </p>
          )}
          <div className="relative flex min-h-0 flex-1 flex-col">
            {loading && <SkeletonText lines={8} className="pointer-events-none absolute inset-x-4 top-4 font-mono" />}
            <textarea
              value={content}
              onChange={(e) => setContent(e.target.value)}
              disabled={loading}
              spellCheck={false}
              aria-label="File content"
              className={`${area} min-h-0 flex-1 resize-none`}
            />
          </div>
          <ErrorBox error={error} />
        </div>
        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-line px-4 py-3">
          <div>
            {!creating && (
              <button
                type="button"
                onClick={() => void remove()}
                disabled={busy}
                className={dangerBtn}
              >
                <Trash2 className="h-5 w-5" />
                Remove file
              </button>
            )}
          </div>
          <div className="flex gap-2">
            <button type="button" onClick={onClose} className={secondaryBtn}>
              Cancel
            </button>
            <button
              type="button"
              onClick={() => void save()}
              disabled={
                busy ||
                loading ||
                (!creating && content === original) ||
                !target.trim()
              }
              className={primaryBtn}
            >
              {busy ? "Saving..." : "Save"}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}

function serverTemplate(adapter: string) {
  return adapter === "codex"
    ? { command: "npx", args: ["-y", "some-mcp-server"], env: { API_KEY: "" } }
    : {
        type: "stdio",
        command: "npx",
        args: ["-y", "some-mcp-server"],
        env: { API_KEY: "" },
      };
}

/** Adds or edits one MCP server as JSON; hutchd seals its secret fields. */
function MCPServerModal({
  adapter,
  name,
  version,
  onClose,
  onSaved,
}: {
  adapter: UserLayerAdapter;
  name?: string | undefined;
  version: number;
  onClose: () => void;
  onSaved: (msg: string) => void;
}) {
  const existing = adapter.mcp?.servers.find((s) => s.name === name);
  const [serverName, setServerName] = useState(name ?? "");
  const [json, setJSON] = useState(
    JSON.stringify(existing?.config ?? serverTemplate(adapter.name), null, 2),
  );
  const { busy, error, setError, run } = useAction();
  const secretFields = adapter.mcp?.secret_fields ?? [];

  const save = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    let server: unknown;
    try {
      server = JSON.parse(json);
    } catch (err) {
      setError(`Not valid JSON: ${errText(err, "")}`);
      return;
    }
    if (!server || typeof server !== "object" || Array.isArray(server)) {
      setError("The server must be a JSON object");
      return;
    }
    await run("Failed to save", async () => {
      await api.putMCPServer(
        version,
        adapter.name,
        serverName.trim(),
        server as Record<string, unknown>,
      );
      onSaved(`Saved MCP server ${serverName.trim()}`);
    });
  };

  return (
    <ModalFrame
      title={name ? `Edit ${name}` : `Add an MCP server to ${adapter.name}`}
      footerHint={adapter.mcp?.file}
      onClose={onClose}
    >
      <form onSubmit={(e) => void save(e)} className="space-y-4" autoComplete="off">
        <p className="text-[12.5px] text-ink-2">
          Its <span className="font-mono">{secretFields.join(", ")}</span> are
          sealed on hutchd; boxes get placeholders.
          {existing?.sealed?.length
            ? " Leave them out to keep the sealed values, or include them to replace them."
            : ""}
        </p>
        <div>
          <label className={label} htmlFor="mcp-name">
            Name
          </label>
          <input
            id="mcp-name"
            value={serverName}
            onChange={(e) => setServerName(e.target.value)}
            disabled={!!name}
            placeholder="linear"
            className={field}
            spellCheck={false}
            autoFocus={!name}
          />
        </div>
        <div>
          <label className={label} htmlFor="mcp-json">
            Server (JSON)
          </label>
          <textarea
            id="mcp-json"
            value={json}
            onChange={(e) => setJSON(e.target.value)}
            rows={10}
            spellCheck={false}
            className={area}
          />
        </div>
        <ErrorBox error={error} />
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button
            type="submit"
            disabled={busy || !serverName.trim()}
            className={primaryBtn}
          >
            {busy ? "Saving..." : "Save server"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
