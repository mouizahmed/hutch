import { useCallback, useEffect, useState } from "react";
import {
  PixelClose as X,
  PixelLock as Lock,
  PixelPlug as Plug,
} from "./PixelIcons";
import {
  api,
  type UserLayerAdapter,
  type UserLayerView,
  errText,
} from "../lib/api";
import { SkeletonLine, SkeletonText } from "./Loading";
import { AgentsTabs, type AgentsTab } from "./AgentsAuthCards";
import { MCPServersCards } from "./MCPServersCards";

const secondaryBtn =
  "inline-flex ui-button items-center justify-center border border-line-2 px-4 text-ink-2 hover:border-line-strong hover:text-ink";

function ErrorBox({ error }: { error: string | null }) {
  if (!error) return null;
  return (
    <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body text-err">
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
 * Read-only inspector for the synced user layer: agent config files, MCP
 * servers, fallback git identity and user-setup.sh pushed via `hutch user sync`.
 * MCP and gateway secrets are sealed on hutchd; this page only sees their names.
 */
export function UserLayerPage({
  onTabChange,
}: {
  onTabChange?: (tab: AgentsTab) => void;
}) {
  const [view, setView] = useState<UserLayerView | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [viewing, setViewing] = useState<{
    adapter: UserLayerAdapter;
    path: string;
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

  return (
    <div className="w-full space-y-6">
      {viewing && (
        <FileViewer
          adapter={viewing.adapter}
          path={viewing.path}
          onClose={() => setViewing(null)}
        />
      )}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">
            {onTabChange ? "Agents" : "Agent config"}
          </h1>
        </div>
      </div>

      {onTabChange && <AgentsTabs active="config" onChange={onTabChange} />}

      <div className="flex flex-wrap items-center justify-between gap-2 rounded-[2px] border border-line bg-surface-2 px-5 py-3.5 text-ui-body text-ink-2">
        <span>
          Read-only view of local config synced from your computer with{" "}
          <code className="font-mono text-ink">hutch user sync</code>. MCP and
          gateway secrets are sealed on hutchd; boxes receive placeholders.
        </span>
        {view && (
          <span className="shrink-0 font-mono text-ui-meta text-ink-3">
            {view.version > 0 ? `Synced · v${view.version}` : "Not synced yet"}
          </span>
        )}
      </div>

      <ErrorBox error={error} />

      <MCPServersCards />

      {!view && loading && (
        <div role="status" aria-label="Loading agent config" className="space-y-6">
          <div className="rounded-[2px] border border-line bg-surface">
            <div className="border-b border-line px-5 py-3">
              <SkeletonLine width="110px" className="h-[13px]" />
            </div>
            <div className="grid gap-4 p-5 sm:grid-cols-2">
              <div className="space-y-2">
                <SkeletonLine width="70px" className="h-[11px] opacity-60" />
                <SkeletonLine width="180px" className="h-[14px]" />
              </div>
              <div className="space-y-2">
                <SkeletonLine width="80px" className="h-[11px] opacity-60" />
                <SkeletonLine width="220px" className="h-[14px]" />
              </div>
            </div>
          </div>
          {[0, 1].map((i) => (
            <div key={i} className="rounded-[2px] border border-line bg-surface">
              <div className="border-b border-line px-5 py-3">
                <SkeletonLine width={i === 0 ? "76px" : "62px"} className="h-[13px]" />
              </div>
              <div className="divide-y divide-line">
                {[0, 1].map((j) => (
                  <div key={j} className="flex items-center justify-between gap-3 px-5 py-3.5">
                    <div className="min-w-0 flex-1 space-y-1.5">
                      <SkeletonLine width={j === 0 ? "180px" : "140px"} className="h-[12px]" />
                      <SkeletonLine width={j === 0 ? "260px" : "210px"} className="h-[11px] opacity-60" />
                    </div>
                    <SkeletonLine width="48px" className="h-[12px]" />
                  </div>
                ))}
              </div>
            </div>
          ))}
        </div>
      )}

      {view && (
        <>
          <IdentityCard view={view} />
          {view.adapters
            .filter((a) => a.sources.length > 0 || a.files.length > 0 || a.mcp)
            .map((a) => (
              <div
                key={a.name}
                className="rounded-[2px] border border-line bg-surface"
              >
                <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
                  <span className="font-mono text-ui-body font-medium">
                    {a.name}
                  </span>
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
                          <div className="font-mono text-ui-body text-ink">
                            {s.name}
                          </div>
                          <div className="truncate font-mono text-ui-meta text-ink-3">
                            {serverSummary(s.config)}
                          </div>
                          {s.sealed && s.sealed.length > 0 && (
                            <div className="mt-0.5 inline-flex items-center gap-1 font-mono text-ui-meta text-ink-2">
                              <Lock className="h-5 w-5" />
                              {s.sealed.join(", ")} sealed
                            </div>
                          )}
                        </div>
                      </li>
                    ))}
                  </ul>
                )}
                {a.files.length === 0 ? (
                  <p className="px-5 py-4 text-ui-body text-ink-3">
                    No files synced.{" "}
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
                    onOpen={(path) => setViewing({ adapter: a, path })}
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
        <span className="min-w-0 flex-1 truncate font-mono text-ui-body text-ink">
          {label}
        </span>
        {f.kind !== "file" && (
          <span className="font-mono text-ui-meta text-ink-3">
            {f.kind === "mcp" ? "MCP" : "gateway"}
          </span>
        )}
        <span className="shrink-0 font-mono text-ui-meta text-ink-3">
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
              <span className="min-w-0 flex-1 truncate font-mono text-ui-body text-ink-2">
                {dir}
              </span>
              <span className="shrink-0 font-mono text-ui-meta text-ink-3">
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

function IdentityCard({ view }: { view: UserLayerView }) {
  return (
    <div className="space-y-4 rounded-[2px] border border-line bg-surface px-5 py-4">
      <div className="text-ui-body font-medium">Git identity and setup</div>
      <div className="grid gap-4 sm:grid-cols-2">
        <div>
          <div className="mb-1 text-ui-meta font-medium text-ink-2">
            Git name
          </div>
          <div className="font-mono text-ui-body text-ink">
            {view.git_name || <span className="text-ink-3">Not set</span>}
          </div>
        </div>
        <div>
          <div className="mb-1 text-ui-meta font-medium text-ink-2">
            Git email
          </div>
          <div className="font-mono text-ui-body text-ink">
            {view.git_email || <span className="text-ink-3">Not set</span>}
          </div>
        </div>
      </div>
      <div>
        <div className="mb-1.5 text-ui-meta font-medium text-ink-2">
          user-setup.sh (runs as dev in every new box)
        </div>
        {view.user_setup ? (
          <pre className="max-h-64 overflow-auto rounded-[2px] border border-line-2 bg-bg px-3.5 py-3 font-mono text-ui-body leading-[1.55] text-ink">
            {view.user_setup}
          </pre>
        ) : (
          <div className="font-mono text-ui-body text-ink-3">Not set</div>
        )}
      </div>
      <p className="text-ui-meta text-ink-3">
        Fallback for boxes without a GitHub account. Others commit as their
        project's GitHub account (Agents → GitHub accounts).
      </p>
    </div>
  );
}

/** Read-only viewer for one synced config file. */
function FileViewer({
  adapter,
  path,
  onClose,
}: {
  adapter: UserLayerAdapter;
  path: string;
  onClose: () => void;
}) {
  const [content, setContent] = useState("");
  const [sealed, setSealed] = useState<string[]>([]);
  const [kind, setKind] = useState<string>("file");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let live = true;
    api
      .getUserFile(adapter.name, path)
      .then((f) => {
        if (!live) return;
        setContent(f.content);
        setSealed(f.sealed ?? []);
        setKind(f.kind);
      })
      .catch(
        (err: unknown) =>
          live && setError(errText(err, "Failed to load the file")),
      )
      .finally(() => live && setLoading(false));
    return () => {
      live = false;
    };
  }, [adapter.name, path]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  return (
    <div className="fixed inset-0 z-50 flex items-stretch justify-center bg-[var(--scrim)] sm:items-center sm:p-4">
      <div className="flex h-full w-full flex-col border-line-2 bg-surface text-ink sm:h-[88vh] sm:max-w-[900px] sm:rounded-[2px] sm:border">
        <div className="flex items-center justify-between gap-3 border-b border-line px-4 py-3">
          <div className="min-w-0">
            <h2 className="truncate text-ui-section font-medium">{path}</h2>
            <p className="truncate font-mono text-ui-meta text-ink-3">
              {adapter.name} · read-only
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
          {kind === "mcp" && adapter.mcp && (
            <p className="text-ui-meta text-ink-2">
              MCP secrets ({adapter.mcp.secret_fields.join(", ")}) are sealed on
              hutchd and omitted from this view.
            </p>
          )}
          {sealed.length > 0 && (
            <p className="flex items-center gap-1.5 text-ui-meta text-ink-2">
              <Lock className="h-5 w-5 shrink-0" />
              Sealed on hutchd:{" "}
              <span className="font-mono">{sealed.join(", ")}</span>
            </p>
          )}
          <div className="relative flex min-h-0 flex-1 flex-col">
            {loading ? (
              <div className="min-h-0 flex-1 rounded-[2px] border border-line-2 bg-bg p-4">
                <SkeletonText lines={8} className="font-mono" />
              </div>
            ) : (
              <pre
                aria-label="File content"
                className="min-h-0 flex-1 overflow-auto rounded-[2px] border border-line-2 bg-bg px-3.5 py-3 font-mono text-ui-body leading-[1.55] text-ink"
              >
                {content}
              </pre>
            )}
          </div>
          <ErrorBox error={error} />
        </div>
        <div className="flex items-center justify-between gap-2 border-t border-line px-4 py-3">
          <span className="text-ui-meta text-ink-3">
            Edit locally and run{" "}
            <code className="font-mono text-ink-2">hutch user sync</code>.
          </span>
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Close
          </button>
        </div>
      </div>
    </div>
  );
}
