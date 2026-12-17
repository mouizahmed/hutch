import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  PixelArrowLeft as ArrowLeft,
  PixelCamera as Camera,
  PixelCheck as Check,
  PixelClose as X,
  PixelExternalLink as ExternalLink,
  PixelLock as Lock,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelSearch as Search,
  PixelShield as Shield,
  PixelTerminal as Terminal,
  PixelTrash as Trash2,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import {
  api,
  type Box,
  type CredentialProfile,
  type DoctorCheck,
  type ProjectGitHubAccount,
  type GitHubRepo,
  type OpStreamEvent,
  type Project,
  type ProjectDetail,
  errText,
} from "../lib/api";
import { SkeletonLine, SkeletonList, SkeletonRows, Spinner } from "./Loading";

export interface ActiveOperation {
  title: string;
  subtitle?: string | undefined;
  running: boolean;
  logs: Array<{ stream: "stdout" | "stderr"; text: string }>;
  error?: string | null | undefined;
  doneMessage?: string | null | undefined;
  checks?: DoctorCheck[] | undefined;
  resultBox?: Box | undefined;
  /** hutchd's ID for it, once it has started; Cancel needs it. */
  opId?: string | undefined;
  /** The stream dropped and the console is following the operation again. */
  reconnecting?: boolean | undefined;
  /** Where the box is after hutchd restarted mid-operation. */
  boxNote?: string | null | undefined;
  /** Cancels the operation on hutchd. */
  onCancel?: (() => void) | undefined;
  /** Stops following it; the operation goes on. */
  onDetach?: (() => void) | undefined;
  /** Runs the same request again. */
  onRetry?: (() => void) | undefined;
}

export function OperationLogDrawer({
  op,
  onClose,
  onOpenBoxConsole,
}: {
  op: ActiveOperation;
  onClose: () => void;
  onOpenBoxConsole?: ((box: Box) => void) | undefined;
}) {
  const endRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    endRef.current?.scrollIntoView({ behavior: "auto" });
  }, [op.logs.length, op.error, op.doneMessage]);

  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/75">
      <div className="flex h-full w-full max-w-[760px] flex-col border-l border-line bg-bg">
        <div className="flex items-center justify-between gap-3 border-b border-line px-5 py-4">
          <div className="min-w-0">
            <div className="flex items-center gap-2.5">
              {op.running ? (
                <Spinner className="text-accent" />
              ) : (
                <span
                  className={`h-2 w-2 rounded-full ${op.error ? "bg-err" : "bg-ok-dot"}`}
                />
              )}
              <h2 className="truncate text-[15px] font-medium text-ink">{op.title}</h2>
            </div>
            {op.subtitle && (
              <div className="mt-0.5 truncate font-mono text-[12px] text-ink-3">{op.subtitle}</div>
            )}
          </div>
          <div className="flex items-center gap-2">
            {op.running && op.onCancel && (
              <button
                type="button"
                onClick={op.onCancel}
                className="h-11 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] text-err hover:opacity-90"
              >
                Cancel
              </button>
            )}
            <button
              type="button"
              onClick={onClose}
              className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] border border-line text-ink-2 hover:border-line-strong hover:text-ink"
              title={op.running ? "Close. The operation continues on the machine." : "Close"}
            >
              <X className="h-5 w-5" />
            </button>
          </div>
        </div>

        <div className="flex-1 overflow-y-auto p-5">
          <div className="min-h-[260px] rounded-[2px] border border-line bg-surface p-4 font-mono text-[12px] leading-relaxed text-ink">
            {op.logs.length === 0 ? (
              <div className="flex items-center gap-2.5 text-ink-3">
                {op.running ? (
                  <>
                    <Spinner />
                    <span>Starting operation...</span>
                  </>
                ) : (
                  "No log output."
                )}
              </div>
            ) : (
              <pre className="whitespace-pre-wrap break-words">
                {op.logs.map((chunk, i) => (
                  <span key={i} className={chunk.stream === "stderr" ? "text-warn" : "text-ink"}>
                    {chunk.text}
                  </span>
                ))}
              </pre>
            )}
            <div ref={endRef} />
          </div>

          {op.running && (
            <div className="mt-3 text-[12px] text-ink-3">
              {op.reconnecting && <div className="text-warn">Connection to hutchd lost; reconnecting…</div>}
              <div>Closing this only stops following. The operation continues on the machine.</div>
            </div>
          )}

          {op.checks && op.checks.length > 0 && (
            <div className="mt-4 rounded-[2px] border border-line bg-surface">
              <div className="border-b border-line px-4 py-2.5 text-[11.5px] font-medium text-ink-3">
                Doctor Checks ({op.checks.length})
              </div>
              <div className="divide-y divide-line">
                {op.checks.map((c, idx) => (
                  <div key={idx} className="px-4 py-3 text-[12.5px]">
                    <div className="flex items-center gap-2">
                      <span
                        className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-[11px] uppercase ${
                          c.status === "ok"
                            ? "border-ok-line bg-ok-bg text-ok"
                            : c.status === "warn"
                              ? "border-warn text-warn"
                              : "border-err-line bg-err-bg text-err"
                        }`}
                      >
                        {c.status}
                      </span>
                      <span className="font-mono font-medium text-ink">{c.name}</span>
                    </div>
                    {c.detail && <div className="mt-1 text-ink-2">{c.detail}</div>}
                    {c.fix && (
                      <div className="mt-1 font-mono text-[11.5px] text-ink-3">Fix: {c.fix}</div>
                    )}
                  </div>
                ))}
              </div>
            </div>
          )}

          {op.error && (
            <div className="mt-4 flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-[12.5px] text-err">
              <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
              <div className="min-w-0 flex-1">
                <div className="whitespace-pre-wrap break-words">{op.error}</div>
                {op.boxNote && <div className="mt-1 whitespace-pre-wrap break-words text-ink-2">{op.boxNote}</div>}
              </div>
              {op.onRetry && (
                <button
                  type="button"
                  onClick={op.onRetry}
                  className="inline-flex h-11 shrink-0 items-center rounded-[2px] border border-line-strong bg-bg px-4 text-[13px] text-ink hover:bg-surface-2"
                >
                  Retry
                </button>
              )}
            </div>
          )}

          {!op.running && !op.error && op.doneMessage && (
            <div className="mt-4 flex items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-[12.5px] text-ok">
              <div className="flex items-center gap-2">
                <Check className="h-5 w-5 shrink-0" />
                <span>{op.doneMessage}</span>
              </div>
              {op.resultBox && onOpenBoxConsole && (
                <button
                  type="button"
                  onClick={() => {
                    if (op.resultBox) onOpenBoxConsole(op.resultBox);
                  }}
                  className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-strong bg-bg px-4 text-[13px] text-ink hover:bg-surface-2"
                >
                  <Terminal className="h-5 w-5" />
                  Open Console
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}

function previewNormalizedRepo(raw: string): string {
  let s = raw.trim();
  if (!s) return "";
  const proto = s.indexOf("://");
  if (proto >= 0) {
    s = s.slice(proto + 3);
  } else {
    const colon = s.indexOf(":");
    if (colon >= 0 && !s.slice(0, colon).includes("/")) {
      s = s.slice(0, colon) + "/" + s.slice(colon + 1);
    }
  }
  const slash = s.indexOf("/");
  const at = s.indexOf("@");
  if (at >= 0 && (slash === -1 || at < slash)) {
    s = s.slice(at + 1);
  }
  s = s.replace(/\/+$/, "").replace(/\.git$/, "");
  const firstSlash = s.indexOf("/");
  if (firstSlash >= 0) {
    return s.slice(0, firstSlash).toLowerCase() + s.slice(firstSlash);
  }
  return s.toLowerCase();
}

export function AddProjectModal({
  onClose,
  onStartCreate,
}: {
  onClose: () => void;
  onStartCreate: (req: {
    repo: string;
    mode: "register" | "template_box" | "build_snapshot";
    ref?: string | undefined;
    vcpus?: number | undefined;
    mem_mib?: number | undefined;
    disk_gb?: number | undefined;
    image?: string | undefined;
    profile?: string | undefined;
    github?: string | undefined;
  }) => Promise<void>;
}) {
  const [repo, setRepo] = useState("");
  // The GitHub account the repository was picked from; "" for a pasted URL,
  // which hutchd links to one that can push.
  const [account, setAccount] = useState("");
  // The project's own credential profile; "" takes its GitHub account's, else
  // the default one.
  const [profile, setProfile] = useState("");
  const profiles = useProfiles();
  const [sourceTab, setSourceTab] = useState<"github" | "url">("github");
  const [ghLoading, setGhLoading] = useState(true);
  const [ghConnected, setGhConnected] = useState(false);
  const [ghError, setGhError] = useState<string | null>(null);
  const [ghRepos, setGhRepos] = useState<GitHubRepo[]>([]);
  const [ghSearch, setGhSearch] = useState("");
  const [mode, setMode] = useState<"build_snapshot" | "template_box" | "register">("build_snapshot");
  const [showAdvanced, setShowAdvanced] = useState(false);
  const [refName, setRefName] = useState("");
  const [vcpus, setVcpus] = useState("");
  const [memGB, setMemGB] = useState("");
  const [diskGB, setDiskGB] = useState("");
  const [image, setImage] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);

  const loadGitHubRepos = useCallback(async () => {
    setGhLoading(true);
    setGhError(null);
    try {
      const res = await api.listGitHubRepos();
      setGhConnected(res.connected);
      setGhRepos(res.repos);
      if (res.error) setGhError(res.error);
      if (!res.connected) setSourceTab("url");
    } catch (e) {
      setGhError(errText(e));
    } finally {
      setGhLoading(false);
    }
  }, []);

  useEffect(() => {
    void loadGitHubRepos();
  }, [loadGitHubRepos]);

  const filteredRepos = useMemo(() => {
    const q = ghSearch.trim().toLowerCase();
    if (!q) return ghRepos;
    return ghRepos.filter(
      (r) =>
        r.full_name.toLowerCase().includes(q) ||
        (r.description ?? "").toLowerCase().includes(q) ||
        r.account.toLowerCase().includes(q) ||
        (r.language ?? "").toLowerCase().includes(q),
    );
  }, [ghRepos, ghSearch]);
  const severalAccounts = new Set(ghRepos.map((r) => r.account)).size > 1;

  const normalized = useMemo(() => previewNormalizedRepo(repo), [repo]);

  const submit = async () => {
    if (!repo.trim()) return;
    setBusy(true);
    setErr(null);
    try {
      const cpuNum = parseInt(vcpus, 10);
      const memNum = parseInt(memGB, 10);
      const diskNum = parseInt(diskGB, 10);
      await onStartCreate({
        repo: repo.trim(),
        mode,
        ref: refName.trim() || undefined,
        vcpus: cpuNum > 0 ? cpuNum : undefined,
        mem_mib: memNum > 0 ? memNum * 1024 : undefined,
        disk_gb: diskNum > 0 ? diskNum : undefined,
        image: image.trim() || undefined,
        profile: profile || undefined,
        github: account || undefined,
      });
    } catch (e) {
      setErr(errText(e));
      setBusy(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4"
      onMouseDown={(e) => {
        if (e.target === e.currentTarget && !busy) onClose();
      }}
    >
      <div className="max-h-[90dvh] w-full max-w-[600px] overflow-y-auto rounded-[2px] border border-line-2 bg-surface">
        <div className="flex items-center justify-between border-b border-line px-5 py-4">
          <h2 className="text-[15px] font-medium text-ink">Add project</h2>
          <button
            type="button"
            disabled={busy}
            onClick={onClose}
            className="text-ink-3 hover:text-ink disabled:opacity-40"
          >
            <X className="h-5 w-5" />
          </button>
        </div>

        <div className="space-y-4 p-5">
          {/* Source switch: Your GitHub repos vs Custom Git URL */}
          <div className="grid grid-cols-2 overflow-hidden rounded-[2px] border border-line-2">
            <button
              type="button"
              onClick={() => setSourceTab("github")}
              className={`h-11 border-r border-line text-[13px] ${
                sourceTab === "github"
                  ? "bg-accent-bg font-medium text-ink"
                  : "text-ink-2 hover:text-ink"
              }`}
            >
              GitHub repositories{ghRepos.length > 0 ? ` (${ghRepos.length})` : ""}
            </button>
            <button
              type="button"
              onClick={() => setSourceTab("url")}
              className={`h-11 text-[13px] ${
                sourceTab === "url"
                  ? "bg-accent-bg font-medium text-ink"
                  : "text-ink-2 hover:text-ink"
              }`}
            >
              Custom Git URL
            </button>
          </div>

          {sourceTab === "github" ? (
            <div>
              {ghLoading ? (
                <div className="rounded-[2px] border border-line bg-bg">
                  <SkeletonList rows={4} />
                </div>
              ) : !ghConnected ? (
                <div className="rounded-[2px] border border-line bg-bg p-4 text-[12.5px] text-ink-2">
                  GitHub is not connected on <span className="font-mono text-ink">hutchd</span> yet.
                  Sign in on the Agents page, or run{" "}
                  <span className="font-mono text-ink">hutch login gh</span>, to browse your
                  repositories here, or switch to <span className="text-ink">Custom Git URL</span>.
                </div>
              ) : (
                <div className="space-y-2.5">
                  <div className="flex items-center gap-2">
                    <div className="relative flex-1">
                      <Search className="pointer-events-none absolute top-1/2 left-3 h-5 w-5 -translate-y-1/2 text-ink-3" />
                      <input
                        type="text"
                        autoFocus
                        value={ghSearch}
                        onChange={(e) => setGhSearch(e.target.value)}
                        placeholder="Search repositories..."
                        className="h-11 w-full rounded-[2px] border border-line-2 bg-bg pr-3.5 pl-10 font-mono text-[13px] text-ink outline-none placeholder:text-ink-3 focus:border-line-strong"
                      />
                    </div>
                    <button
                      type="button"
                      onClick={() => void loadGitHubRepos()}
                      className="inline-flex h-9.5 w-9.5 items-center justify-center rounded-[2px] border border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
                      title="Refresh GitHub repos"
                    >
                      <RefreshCw className="h-5 w-5" />
                    </button>
                  </div>

                  {ghError && (
                    <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
                      {ghError}
                    </div>
                  )}

                  <div className="max-h-[220px] divide-y divide-line overflow-y-auto rounded-[2px] border border-line bg-bg">
                    {filteredRepos.length === 0 ? (
                      <div className="px-4 py-6 text-center text-[12.5px] text-ink-3">
                        No matching repositories.
                      </div>
                    ) : (
                      filteredRepos.map((r) => {
                        const selected = account === r.account && normalized.toLowerCase() === r.id.toLowerCase();
                        return (
                          <button
                            key={`${r.account} ${r.id}`}
                            type="button"
                            disabled={r.registered}
                            onClick={() => {
                              setRepo(r.id);
                              setAccount(r.account);
                            }}
                            className={`flex w-full items-center justify-between gap-3 px-3.5 py-2.5 text-left transition ${
                              r.registered
                                ? "cursor-not-allowed opacity-45"
                                : selected
                                  ? "bg-accent-bg text-ink"
                                  : "hover:bg-surface-2"
                            }`}
                          >
                            <div className="min-w-0 flex-1">
                              <div className="flex items-center gap-1.5 font-mono text-[12.5px] font-medium text-ink">
                                {r.private && <Lock className="h-5 w-5 shrink-0 text-ink-3" />}
                                <span className="truncate">{r.full_name}</span>
                              </div>
                              {r.description && (
                                <div className="mt-0.5 truncate text-[11.5px] text-ink-3">
                                  {r.description}
                                </div>
                              )}
                            </div>
                            <div className="flex shrink-0 items-center gap-2 font-mono text-[11.5px] text-ink-3">
                              {r.language && <span>{r.language}</span>}
                              {severalAccounts && <span className="text-ink-2">{r.account}</span>}
                              {r.registered ? (
                                <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 text-[10.5px] text-ink-2">
                                  added
                                </span>
                              ) : selected ? (
                                <Check className="h-5 w-5 text-ink" />
                              ) : null}
                            </div>
                          </button>
                        );
                      })
                    )}
                  </div>
                </div>
              )}
              {normalized && (
                <div className="mt-2 font-mono text-[11.5px] text-ink-3">
                  Selected: <span className="text-ink">{normalized}</span>
                  {account && (
                    <>
                      , as <span className="text-ink">{account}</span>
                    </>
                  )}
                </div>
              )}
            </div>
          ) : (
            <div>
              <label className="mb-1.5 block text-[12px] font-medium text-ink-2">
                Git repository URL
              </label>
              <input
                type="text"
                autoFocus
                value={repo}
                onChange={(e) => {
                  setRepo(e.target.value);
                  setAccount("");
                }}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !busy && repo.trim()) void submit();
                }}
                placeholder="https://github.com/owner/repo or git@github.com:owner/repo.git"
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink outline-none placeholder:text-ink-3 focus:border-line-strong"
              />
              {normalized && (
                <div className="mt-1.5 font-mono text-[11.5px] text-ink-3">
                  Project ID: <span className="text-ink-2">{normalized}</span>
                </div>
              )}
              {ghConnected && !account && (
                <p className="mt-1.5 text-[11.5px] text-ink-3">
                  It&apos;s linked to the GitHub account that can push to it, the main one first.
                </p>
              )}
            </div>
          )}

          {profiles.length > 1 && (
            <div>
              <div className="mb-1.5 text-[12px] font-medium text-ink-2">Credential profile</div>
              <PixelSelect
                ariaLabel="Credential profile"
                value={profile}
                onChange={setProfile}
                options={[
                  { value: "", label: "Its GitHub account's, else the default" },
                  ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
                ]}
              />
              <p className="mt-1.5 text-[11.5px] text-ink-3">
                Its boxes and template builds take this profile&apos;s agent logins.
              </p>
            </div>
          )}

          <div>
            <div className="mb-1.5 text-[12px] font-medium text-ink-2">Setup mode</div>
            <div className="grid grid-cols-1 gap-2">
              {(
                [
                  {
                    id: "build_snapshot",
                    title: "Build & snapshot now",
                    desc: "Register, clone remote repo, build .hutch/ (or base image), and snapshot v1 so + Box works immediately.",
                  },
                  {
                    id: "template_box",
                    title: "Boot template box",
                    desc: "Register and clone into <slug>-template so you can open Console to customize .hutch/ before snapshotting.",
                  },
                  {
                    id: "register",
                    title: "Register only",
                    desc: "Add the project record without booting a VM yet (good if you want to upload project secrets first).",
                  },
                ] as const
              ).map((opt) => {
                const active = mode === opt.id;
                return (
                  <button
                    key={opt.id}
                    type="button"
                    onClick={() => setMode(opt.id)}
                    className={`rounded-[2px] border px-3.5 py-2.5 text-left transition ${
                      active
                        ? "border-accent-line bg-accent-bg text-ink"
                        : "border-line bg-bg text-ink-2 hover:border-line-2 hover:text-ink"
                    }`}
                  >
                    <div className="text-[12.5px] font-medium text-ink">{opt.title}</div>
                    <div className="mt-0.5 text-[11.5px] text-ink-3">{opt.desc}</div>
                  </button>
                );
              })}
            </div>
          </div>

          {mode !== "register" && (
            <div>
              <button
                type="button"
                onClick={() => setShowAdvanced((v) => !v)}
                className="text-[12px] text-ink-2 underline underline-offset-4 hover:text-ink"
              >
                {showAdvanced ? "Hide build overrides" : "Build overrides (branch, size, image)"}
              </button>
              {showAdvanced && (
                <div className="mt-3 grid grid-cols-2 gap-3 rounded-[2px] border border-line bg-bg p-3.5">
                  <div className="col-span-2">
                    <label className="mb-1 block text-[11.5px] text-ink-3">
                      Branch / Ref (default: remote HEAD)
                    </label>
                    <input
                      type="text"
                      value={refName}
                      onChange={(e) => setRefName(e.target.value)}
                      placeholder="main"
                      className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11.5px] text-ink-3">vCPUs</label>
                    <input
                      type="number"
                      min={1}
                      value={vcpus}
                      onChange={(e) => setVcpus(e.target.value)}
                      placeholder="default"
                      className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11.5px] text-ink-3">Memory (GB)</label>
                    <input
                      type="number"
                      min={1}
                      value={memGB}
                      onChange={(e) => setMemGB(e.target.value)}
                      placeholder="default"
                      className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11.5px] text-ink-3">Disk (GB)</label>
                    <input
                      type="number"
                      min={10}
                      value={diskGB}
                      onChange={(e) => setDiskGB(e.target.value)}
                      placeholder="default"
                      className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-[11.5px] text-ink-3">Base image</label>
                    <input
                      type="text"
                      value={image}
                      onChange={(e) => setImage(e.target.value)}
                      placeholder="default / .hutch/Dockerfile"
                      className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                    />
                  </div>
                </div>
              )}
            </div>
          )}

          {err && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
              {err}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 border-t border-line pt-4">
            <button
              type="button"
              disabled={busy}
              onClick={onClose}
              className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:text-ink disabled:opacity-40"
            >
              Cancel
            </button>
            <button
              type="button"
              disabled={busy || !repo.trim()}
              onClick={() => void submit()}
              className="h-11 rounded-[2px] border border-cta bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
            >
              {busy
                ? "Starting..."
                : mode === "register"
                  ? "Register project"
                  : mode === "template_box"
                    ? "Register & boot template"
                    : "Register, build & snapshot"}
            </button>
          </div>
        </div>
      </div>
    </div>
  );
}

/** The credential profiles, or none while loading or when the caller can't list them. */
function useProfiles(refreshSeq?: number): CredentialProfile[] {
  const [profiles, setProfiles] = useState<CredentialProfile[]>([]);
  useEffect(() => {
    let live = true;
    api.listProfiles().then(
      (res) => live && setProfiles(res.profiles),
      () => live && setProfiles([]),
    );
    return () => {
      live = false;
    };
  }, [refreshSeq]);
  return profiles;
}

export function ProjectsPage({
  loaded,
  projects,
  boxes,
  onAddProject,
  onOpenProject,
  onNewBoxForProject,
}: {
  /** The first fleet load has come back; until then the list is a skeleton. */
  loaded: boolean;
  projects: Project[];
  boxes: Box[];
  onAddProject: () => void;
  onOpenProject: (projectId: string) => void;
  onNewBoxForProject: (projectId: string) => void;
}) {
  const profiles = useProfiles();
  const [profileFilter, setProfileFilter] = useState("");
  // With one profile there's nothing to tell apart.
  const showProfiles = profiles.length > 1;
  const cols = showProfiles ? 8 : 7;
  // A filter whose profile was deleted or renamed shows everything.
  const filter = showProfiles && profiles.some((p) => p.name === profileFilter) ? profileFilter : "";
  const shown = filter ? projects.filter((p) => p.box_profile === filter) : projects;
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Projects</h1>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {showProfiles && (
            <div className="w-[200px]">
              <PixelSelect
                ariaLabel="Filter by credential profile"
                value={filter}
                onChange={setProfileFilter}
                options={[
                  { value: "", label: "All profiles" },
                  ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
                ]}
              />
            </div>
          )}
          <button
            type="button"
            onClick={onAddProject}
            className="inline-flex h-11 items-center gap-2 rounded-[2px] border border-cta bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
          >
            <Plus className="h-5 w-5" />
            Add project
          </button>
        </div>
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Project</th>
              <th className="px-5 py-3.5">Slug</th>
              <th className="px-5 py-3.5">GitHub</th>
              {showProfiles && <th className="px-5 py-3.5">Profile</th>}
              <th className="px-5 py-3.5">Template</th>
              <th className="px-5 py-3.5">Secrets</th>
              <th className="px-5 py-3.5">Active boxes</th>
              <th className="px-5 py-3.5 text-right">Action</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {!loaded ? (
              <SkeletonRows cols={cols} rows={3} rowHeightClass="h-11" />
            ) : projects.length === 0 ? (
              <tr>
                <td colSpan={cols} className="px-5 py-10 text-center text-ink-3">
                  No projects registered yet. Click{" "}
                  <button
                    type="button"
                    onClick={onAddProject}
                    className="text-ink underline underline-offset-4"
                  >
                    Add project
                  </button>{" "}
                  or run <span className="font-mono">hutch init</span> inside a repo.
                </td>
              </tr>
            ) : shown.length === 0 ? (
              <tr>
                <td colSpan={cols} className="px-5 py-10 text-center text-ink-3">
                  No projects take the profile <span className="font-mono">{filter}</span>.
                </td>
              </tr>
            ) : (
              shown.map((p) => {
                const count =
                  p.active_boxes ??
                  boxes.filter((b) => b.project === p.id && b.kind !== "version" && b.kind !== "template")
                    .length;
                const hasTemplate = (p.latest_version ?? 0) > 0;
                return (
                  <tr
                    key={p.id}
                    onClick={() => onOpenProject(p.id)}
                    className="cursor-pointer hover:bg-surface-2"
                  >
                    <td className="px-5 py-4 font-mono font-medium text-ink">{p.id}</td>
                    <td className="px-5 py-4 font-mono text-[12.5px] text-ink-2">{p.slug}</td>
                    <td className="px-5 py-4 font-mono text-[12.5px] whitespace-nowrap text-ink-2">{p.github || "—"}</td>
                    {showProfiles && (
                      <td className="px-5 py-4 font-mono text-[12px]">
                        <span className="rounded-[2px] border border-line-2 px-2 py-0.5 text-ink-2">
                          {p.box_profile}
                        </span>
                        {!p.profile && (
                          <div className="mt-1 whitespace-nowrap text-ink-3">
                            {p.profile_from === "github" ? `follows ${p.github}` : "follows default"}
                          </div>
                        )}
                      </td>
                    )}
                    <td className="px-5 py-4 font-mono text-[12px]">
                      {hasTemplate ? (
                        <span className="inline-flex items-center gap-1.5 text-ink">
                          <span className="h-1.5 w-1.5 rounded-full bg-ok-dot" />v{p.latest_version}
                          {p.latest_commit && (
                            <span className="text-ink-3">· {p.latest_commit.slice(0, 7)}</span>
                          )}
                        </span>
                      ) : p.template_box ? (
                        <span className="inline-flex items-center gap-1.5 text-warn">
                          <span className="h-1.5 w-1.5 rounded-full bg-warn" />
                          template box ({p.template_box_state || "open"})
                        </span>
                      ) : (
                        <span className="text-ink-3">no template</span>
                      )}
                    </td>
                    <td className="px-5 py-4 font-mono text-[12px] text-ink-2">
                      {(p.secrets_count ?? 0) > 0
                        ? `${p.secrets_count} file${p.secrets_count === 1 ? "" : "s"}`
                        : "—"}
                    </td>
                    <td className="px-5 py-4 font-mono text-[12.5px] text-ink-2">{count}</td>
                    <td className="px-5 py-4 text-right" onClick={(e) => e.stopPropagation()}>
                      <div className="inline-flex items-center gap-2">
                        {hasTemplate ? (
                          <button
                            type="button"
                            onClick={() => onNewBoxForProject(p.id)}
                            className="inline-flex h-11 items-center gap-1 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
                          >
                            <Plus className="h-5 w-5" />
                            Box
                          </button>
                        ) : (
                          <button
                            type="button"
                            onClick={() => onOpenProject(p.id)}
                            className="inline-flex h-11 items-center gap-1 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
                          >
                            Setup
                          </button>
                        )}
                      </div>
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

/**
 * ProjectGitHubCard shows and changes the GitHub account a project's boxes use.
 */
function ProjectGitHubCard({
  project,
  refreshSeq,
  onChanged,
  onNotify,
}: {
  project: Project;
  refreshSeq: number;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [accounts, setAccounts] = useState<ProjectGitHubAccount[] | null>(null);
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    let live = true;
    api.projectGitHubAccounts(project.id).then(
      (res) => live && setAccounts(res.accounts),
      () => live && setAccounts([]),
    );
    return () => {
      live = false;
    };
  }, [project.id, refreshSeq]);
  // Those that can see the repository, and the one it has.
  const usable = (accounts ?? []).filter((a) => a.access !== "none" || a.login === project.github);
  const current = accounts?.find((a) => a.login === project.github);

  const change = async (next: string) => {
    if (saving || next === (project.github ?? "")) return;
    setSaving(true);
    try {
      await api.setProjectGitHub(project.id, next);
      onNotify(next ? `${project.slug} uses the GitHub account ${next}` : `${project.slug} has no GitHub account`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="flex flex-wrap items-center justify-between gap-4 rounded-[2px] border border-line bg-surface px-5 py-3.5">
      <div className="min-w-0 flex-1">
        <h2 className="text-[14px] font-medium text-ink">GitHub account</h2>
        <p className="mt-1 text-[12px] text-ink-3">
          Its boxes clone, push and commit as this account. Running boxes switch at once, sleeping ones when they wake.
        </p>
        {!project.github && (
          <p className="mt-1 text-[12px] text-warn">
            Without one, its boxes can&apos;t push or clone private repositories.
          </p>
        )}
        {(current?.access === "none" || current?.access === "read") && (
          <p className="mt-1 text-[12px] text-warn">
            {current.login} {current.access === "none" ? "can't see this repository" : "can read this repository but not push to it"}.
          </p>
        )}
      </div>
      <div className="w-[280px] max-w-full">
        <PixelSelect
          ariaLabel="GitHub account"
          value={project.github ?? ""}
          onChange={(v) => void change(v)}
          options={[
            { value: "", label: accounts?.length === 0 ? "None signed in" : "None" },
            // Until they load, the one it has.
            ...(accounts === null && project.github ? [{ value: project.github, label: project.github }] : []),
            ...usable.map((a) => ({
              value: a.login,
              label: `${a.login}${a.main ? " ★" : ""}${a.access === "read" ? " (read only)" : ""}`,
            })),
          ]}
        />
      </div>
    </div>
  );
}

/**
 * ProjectProfileCard shows and changes the credential profile a project's
 * boxes take. It's hidden while there is only one profile to take.
 */
function ProjectProfileCard({
  project,
  refreshSeq,
  onChanged,
  onNotify,
}: {
  project: Project;
  refreshSeq: number;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const profiles = useProfiles(refreshSeq);
  const [saving, setSaving] = useState(false);
  if (profiles.length <= 1) return null;

  const change = async (next: string) => {
    if (saving || next === (project.profile ?? "")) return;
    setSaving(true);
    try {
      await api.setProjectProfile(project.id, next);
      onNotify(next ? `${project.slug} takes the profile ${next}` : `${project.slug} has no profile of its own`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="flex flex-wrap items-center justify-between gap-4 rounded-[2px] border border-line bg-surface px-5 py-3.5">
      <div className="min-w-0 flex-1">
        <h2 className="text-[14px] font-medium text-ink">Credential profile</h2>
        <p className="mt-1 text-[12px] text-ink-3">
          New boxes and template builds take this profile&apos;s logins. Existing boxes keep theirs.
        </p>
        {!project.profile && (
          <p className="mt-1 text-[12px] text-ink-3">
            They take {project.box_profile},{" "}
            {project.profile_from === "github" ? `from its GitHub account ${project.github}` : "the default"}.
          </p>
        )}
      </div>
      <div className="w-[280px] max-w-full">
        <PixelSelect
          ariaLabel="Credential profile"
          value={project.profile ?? ""}
          onChange={(v) => void change(v)}
          options={[
            { value: "", label: "None of its own" },
            ...profiles.map((p) => ({ value: p.name, label: p.name })),
          ]}
        />
      </div>
    </div>
  );
}

export function ProjectDetailPage({
  projectId,
  onBack,
  onOpenBox,
  onOpenBoxConsole,
  onNewBoxForProject,
  onRunOperation,
  onDeleted,
  onProjectChanged,
  onNotify,
  refreshSeq,
}: {
  projectId: string;
  onBack: () => void;
  onOpenBox: (boxId: string) => void;
  onOpenBoxConsole: (box: Box) => void;
  onNewBoxForProject: (projectId: string) => void;
  onRunOperation: (
    title: string,
    subtitle: string,
    endpoint: string,
    body: Record<string, unknown>,
    opts?: { onDone?: ((ev: OpStreamEvent) => void) | undefined},
  ) => void;
  onDeleted: () => void;
  /** The project's settings changed: reload the projects list. */
  onProjectChanged: () => void;
  onNotify: (msg: string) => void;
  refreshSeq: number;
}) {
  const [detail, setDetail] = useState<ProjectDetail | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState<string | null>(null);
  const [refTarget, setRefTarget] = useState<"remote" | "head" | "custom">("remote");
  const [customRef, setCustomRef] = useState("");
  const [confirmDelete, setConfirmDelete] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [versionToRemove, setVersionToRemove] = useState<number | null>(null);

  // Secret form state
  const [showAddSecret, setShowAddSecret] = useState(false);
  const [secretPath, setSecretPath] = useState(".env");
  const [secretMode, setSecretMode] = useState("0600");
  const [secretText, setSecretText] = useState("");
  const [secretBase64, setSecretBase64] = useState<string | null>(null);
  const [secretSaving, setSecretSaving] = useState(false);

  const load = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const d = await api.getProjectDetail(projectId);
      setDetail(d);
    } catch (e) {
      setError(errText(e));
    } finally {
      setLoading(false);
    }
  }, [projectId]);

  useEffect(() => {
    void load();
  }, [load, refreshSeq]);

  const effectiveRef =
    refTarget === "remote" ? "remote" : refTarget === "head" ? "head" : customRef.trim();

  const handleOpenTemplateShell = () => {
    if (detail?.template_box && detail.template_box.state === "running") {
      onOpenBoxConsole(detail.template_box);
      return;
    }
    onRunOperation(
      "Boot template box",
      projectId,
      "/v1/projects/template-box",
      { id: projectId },
      {
        onDone: (ev) => {
          void load();
          if (ev.box) {
            onOpenBoxConsole(ev.box);
          }
        },
      },
    );
  };

  const handleBuild = () => {
    onRunOperation(
      "Build template",
      `${projectId} (${effectiveRef || "remote HEAD"})`,
      "/v1/projects/template-build",
      { id: projectId, ref: effectiveRef || undefined },
      {
        onDone: () => {
          void load();
        },
      },
    );
  };

  const handleSnapshot = () => {
    onRunOperation(
      "Snapshot template",
      `${projectId} (${effectiveRef || "remote HEAD"})`,
      "/v1/projects/template-snapshot",
      { id: projectId, ref: effectiveRef || undefined },
      {
        onDone: () => {
          void load();
        },
      },
    );
  };

  const handleDoctor = () => {
    onRunOperation(
      "Template doctor",
      `${projectId} (${effectiveRef || "remote HEAD"})`,
      "/v1/projects/doctor",
      { id: projectId, ref: effectiveRef || undefined },
      {
        onDone: () => {
          void load();
        },
      },
    );
  };

  const handleDeleteProject = async () => {
    setDeleting(true);
    try {
      await api.deleteProject(projectId);
      onNotify(`Removed ${projectId}`);
      onDeleted();
    } catch (e) {
      onNotify(errText(e));
      setDeleting(false);
      setConfirmDelete(false);
    }
  };

  const handleUploadSecretFile = (file: File) => {
    if (!secretPath || secretPath === ".env") {
      setSecretPath(file.name);
    }
    const reader = new FileReader();
    reader.onload = () => {
      const result = reader.result;
      if (typeof result === "string") {
        const comma = result.indexOf(",");
        setSecretBase64(comma >= 0 ? result.slice(comma + 1) : result);
        setSecretText("");
      }
    };
    reader.readAsDataURL(file);
  };

  const handleSaveSecret = async () => {
    if (!secretPath.trim()) return;
    setSecretSaving(true);
    try {
      const parsedMode = parseInt(secretMode.trim(), 8);
      await api.upsertProjectSecret({
        project: projectId,
        path: secretPath.trim(),
        mode: Number.isFinite(parsedMode) && parsedMode > 0 ? parsedMode : 0o600,
        text: secretBase64 ? undefined : secretText,
        data_base64: secretBase64 ?? undefined,
      });
      setSecretPath(".env");
      setSecretText("");
      setSecretBase64(null);
      setShowAddSecret(false);
      onNotify(`Sealed secret ${secretPath.trim()}`);
      await load();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSecretSaving(false);
    }
  };

  const handleDeleteSecret = async (filePath: string) => {
    try {
      await api.deleteProjectSecret(projectId, filePath);
      onNotify(`Removed secret ${filePath}`);
      await load();
    } catch (e) {
      onNotify(errText(e));
    }
  };

  if (loading && !detail) {
    return (
      <div className="w-full space-y-6">
        <div>
          <button
            type="button"
            onClick={onBack}
            className="mb-3 inline-flex items-center gap-1.5 text-[12.5px] text-ink-2 hover:text-ink"
          >
            <ArrowLeft className="h-5 w-5" />
            Projects
          </button>
          <div role="status" aria-label="Loading project" className="flex flex-wrap items-start justify-between gap-4">
            <div className="min-w-0 flex-1">
              <div className="flex h-[30px] items-center gap-2.5">
                <SkeletonLine width="260px" className="h-[18px]" />
                <SkeletonLine width="64px" className="h-[20px] opacity-60" />
              </div>
              <div className="mt-1 flex h-[19px] items-center">
                <SkeletonLine width="320px" className="h-[12px] opacity-70" />
              </div>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <SkeletonLine width="96px" className="h-11" />
              <SkeletonLine width="128px" className="h-11" />
              <SkeletonLine width="80px" className="h-11" />
            </div>
          </div>
        </div>
        <div className="rounded-[2px] border border-line bg-surface p-5 space-y-3">
          <SkeletonLine width="140px" className="h-[13px]" />
          <SkeletonLine width="70%" className="h-[11px] opacity-70" />
          <SkeletonLine width="52%" className="h-[11px] opacity-70" />
        </div>
        <div className="rounded-[2px] border border-line bg-surface p-5 space-y-3">
          <SkeletonLine width="120px" className="h-[13px]" />
          <SkeletonLine width="62%" className="h-[11px] opacity-70" />
          <SkeletonLine width="44%" className="h-[11px] opacity-70" />
        </div>
      </div>
    );
  }

  if (error || !detail) {
    return (
      <div className="w-full">
        <button
          type="button"
          onClick={onBack}
          className="mb-4 inline-flex items-center gap-1.5 text-[12.5px] text-ink-2 hover:text-ink"
        >
          <ArrowLeft className="h-5 w-5" />
          Projects
        </button>
        <div className="rounded-[2px] border border-err-line bg-err-bg p-6 text-[13px] text-err">
          {error || `Project ${projectId} not found.`}
        </div>
      </div>
    );
  }

  const latest = detail.templates.at(0);
  const peaks = detail.project.peaks;

  return (
    <div className="w-full space-y-6">
      <div>
        <button
          type="button"
          onClick={onBack}
          className="mb-3 inline-flex items-center gap-1.5 text-[12.5px] text-ink-2 hover:text-ink"
        >
          <ArrowLeft className="h-5 w-5" />
          Projects
        </button>

        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="break-all font-mono text-[21px] font-medium leading-none tracking-[-0.02em] text-ink">
                {detail.project.id}
              </h1>
              <span className="rounded-[2px] border border-line-2 px-2 py-0.5 font-mono text-[11.5px] text-ink-2">
                {detail.project.slug}
              </span>
              <a
                href={`https://${detail.project.id}`}
                target="_blank"
                rel="noreferrer"
                className="inline-flex items-center gap-1 text-[12px] text-ink-3 hover:text-ink"
                title="Open repository"
              >
                <ExternalLink className="h-5 w-5" />
              </a>
            </div>
          </div>

          <div className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              disabled={!latest}
              onClick={() => onNewBoxForProject(projectId)}
              title={!latest ? "Snapshot a template version first" : "Create a new box from this project"}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-cta bg-cta pl-3.5 pr-4 text-[13px] font-medium leading-none text-cta-ink hover:bg-cta-hover disabled:opacity-40"
            >
              <Plus className="h-5 w-5 shrink-0" />
              New box
            </button>
            <button
              type="button"
              onClick={handleOpenTemplateShell}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] leading-none text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Terminal className="h-5 w-5 shrink-0" />
              Template shell
            </button>
            <button
              type="button"
              onClick={handleBuild}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] leading-none text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Play className="h-5 w-5 shrink-0" />
              Build
            </button>
            <button
              type="button"
              onClick={handleSnapshot}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] leading-none text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Camera className="h-5 w-5 shrink-0" />
              Snapshot
            </button>
            <button
              type="button"
              onClick={handleDoctor}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] leading-none text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Shield className="h-5 w-5 shrink-0" />
              Doctor
            </button>
            <button
              type="button"
              onClick={() => setConfirmDelete(true)}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] leading-none text-err hover:opacity-90"
            >
              <Trash2 className="h-5 w-5 shrink-0" />
              Remove
            </button>
          </div>
        </div>
      </div>

      {/* Build source selector & status strip */}
      <div className="grid grid-cols-1 divide-y divide-line rounded-[2px] border border-line bg-surface lg:grid-cols-3 lg:divide-x lg:divide-y-0">
        <div className="px-5 py-3.5">
          <div className="text-[11.5px] text-ink-3">Build source ref</div>
          <div className="mt-2 grid w-full grid-cols-3 divide-x divide-line rounded-[2px] border border-line bg-bg">
            {(
              [
                { id: "remote", label: "origin/HEAD" },
                { id: "head", label: "Template HEAD" },
                { id: "custom", label: "Custom" },
              ] as const
            ).map((opt) => (
              <button
                key={opt.id}
                type="button"
                onClick={() => setRefTarget(opt.id)}
                className={`h-9.5 px-2 font-mono text-[12.5px] transition-colors ${
                  refTarget === opt.id
                    ? "bg-accent-bg font-medium text-ink"
                    : "text-ink-2 hover:bg-surface-2 hover:text-ink"
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>
          {refTarget === "custom" && (
            <input
              type="text"
              value={customRef}
              onChange={(e) => setCustomRef(e.target.value)}
              placeholder="branch, tag, or commit SHA"
              className="mt-2 h-9 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink outline-none focus:border-line-strong"
            />
          )}
        </div>

        <div className="px-5 py-3.5">
          <div className="text-[11.5px] text-ink-3">Template box</div>
          {detail.template_box ? (
            <div className="mt-2 min-w-0">
              <div className="flex items-center gap-2 font-mono text-[13px] text-ink">
                <span
                  className={`h-2 w-2 rounded-full ${
                    detail.template_box.state === "running" ? "bg-ok-dot" : "bg-ink-3"
                  }`}
                />
                {detail.template_box.id}
              </div>
              <div className="mt-0.5 font-mono text-[11.5px] text-ink-3">
                {detail.template_box.state} · {detail.template_box.vcpus} vCPU /{" "}
                {(detail.template_box.mem_mib / 1024).toFixed(0)} GB
              </div>
            </div>
          ) : (
            <div className="mt-2">
              <div className="flex items-center gap-2 font-mono text-[13px] text-ink-2">
                <span className="h-2 w-2 rounded-full bg-line-2" />
                none
              </div>
              <div className="mt-0.5 font-mono text-[11.5px] text-ink-3">
                boots on Template shell or Build
              </div>
            </div>
          )}
        </div>

        <div className="px-5 py-3.5">
          <div className="text-[11.5px] text-ink-3">Last build peak usage</div>
          {peaks && (peaks.mem_mib || peaks.cpus) ? (
            <div className="mt-2">
              <div className="font-mono text-[13px] text-ink">
                {((peaks.mem_mib ?? 0) / 1024).toFixed(1)} GB RAM · {(peaks.cpus ?? 0).toFixed(1)}{" "}
                vCPU
              </div>
              <div className="mt-0.5 font-mono text-[11.5px] text-ink-3">
                of {peaks.of_vcpus ?? "—"} vCPU / {((peaks.of_mib ?? 0) / 1024).toFixed(0)} GB
              </div>
            </div>
          ) : (
            <div className="mt-2">
              <div className="font-mono text-[13px] text-ink-2">none</div>
              <div className="mt-0.5 font-mono text-[11.5px] text-ink-3">
                no verified build yet
              </div>
            </div>
          )}
        </div>
      </div>

      <ProjectGitHubCard
        project={detail.project}
        refreshSeq={refreshSeq}
        onChanged={async () => {
          onProjectChanged();
          await load();
        }}
        onNotify={onNotify}
      />
      <ProjectProfileCard
        project={detail.project}
        refreshSeq={refreshSeq}
        onChanged={async () => {
          onProjectChanged();
          await load();
        }}
        onNotify={onNotify}
      />

      {/* Template Versions */}
      <div className="rounded-[2px] border border-line bg-surface">
        <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
          <h2 className="text-[14px] font-medium text-ink">Template versions</h2>
          <span className="font-mono text-[11.5px] text-ink-3">{detail.templates.length} stored</span>
        </div>
        <div className="overflow-x-auto">
          <table className="w-full border-collapse text-left">
            <thead>
              <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
                <th className="px-5 py-3">Version</th>
                <th className="px-5 py-3">Commit</th>
                <th className="px-5 py-3">Size</th>
                <th className="px-5 py-3">Image</th>
                <th className="px-5 py-3">Secrets</th>
                <th className="px-5 py-3 text-right">Created</th>
                <th className="px-5 py-3"><span className="sr-only">Actions</span></th>
              </tr>
            </thead>
            <tbody className="divide-y divide-line text-[12.5px]">
              {detail.templates.length === 0 ? (
                <tr>
                  <td colSpan={7} className="px-5 py-6 text-center text-ink-3">
                    No template snapshots yet. Click <span className="text-ink-2">Snapshot</span>{" "}
                    above to build and freeze v1.
                  </td>
                </tr>
              ) : (
                detail.templates.map((t, i) => (
                  <tr key={t.version} className="hover:bg-surface-2">
                    <td className="px-5 py-3.5 font-mono font-medium text-ink">
                      v{t.version}
                      {i === 0 && (
                        <span className="ml-2 rounded-[2px] border border-ok-line bg-ok-bg px-1.5 py-0.5 text-[11px] text-ok">
                          latest
                        </span>
                      )}
                    </td>
                    <td className="px-5 py-3.5 font-mono text-[12px] text-ink-2">
                      {t.commit ? t.commit.slice(0, 12) : "—"}
                    </td>
                    <td className="px-5 py-3.5 font-mono text-[12px] text-ink-2">
                      {t.vcpus} vCPU / {(t.mem_mib / 1024).toFixed(0)} GB
                    </td>
                    <td className="px-5 py-3.5 font-mono text-[12px] text-ink-3">
                      {t.image || "default"}
                    </td>
                    <td className="px-5 py-3.5 font-mono text-[11.5px] text-ink-3">
                      {t.secrets ? t.secrets.slice(0, 12) : "none"}
                    </td>
                    <td className="px-5 py-3.5 text-right font-mono text-[12px] text-ink-2">
                      {new Date(t.created).toLocaleString(undefined, {
                        day: "numeric",
                        month: "short",
                        hour: "2-digit",
                        minute: "2-digit",
                      })}
                    </td>
                    <td className="px-5 py-3.5 text-right">
                      {i > 0 && (
                        <button
                          type="button"
                          aria-label={`Remove template v${t.version}`}
                          onClick={() => setVersionToRemove(t.version)}
                          className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-3 hover:bg-err-bg hover:text-err"
                        >
                          <Trash2 className="h-5 w-5" />
                        </button>
                      )}
                    </td>
                  </tr>
                ))
              )}
            </tbody>
          </table>
        </div>
      </div>

      {/* Sealed Project Secrets */}
      <div>
        <div className="rounded-[2px] border border-line bg-surface">
          <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-2.5">
            <h2 className="text-[14px] font-medium text-ink">Project secrets</h2>
            <button
              type="button"
              onClick={() => setShowAddSecret((v) => !v)}
              className="inline-flex h-8 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Plus className="h-5 w-5" />
              {showAddSecret ? "Cancel" : "Add / update file"}
            </button>
          </div>

        {showAddSecret && (
          <div className="space-y-3 border-b border-line bg-bg p-5">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
              <div className="sm:col-span-2">
                <label className="mb-1 block text-[11.5px] text-ink-3">
                  Relative path in /workspace
                </label>
                <input
                  type="text"
                  value={secretPath}
                  onChange={(e) => setSecretPath(e.target.value)}
                  placeholder=".env or config/secrets.json"
                  className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                />
              </div>
              <div>
                <label className="mb-1 block text-[11.5px] text-ink-3">File mode (octal)</label>
                <input
                  type="text"
                  value={secretMode}
                  onChange={(e) => setSecretMode(e.target.value)}
                  placeholder="0600"
                  className="h-11 w-full rounded-[2px] border border-line-2 bg-surface px-3.5 font-mono text-[13px] text-ink outline-none focus:border-line-strong"
                />
              </div>
            </div>

            <div>
              <div className="mb-1 flex items-center justify-between">
                <label className="text-[11.5px] text-ink-3">Secret file content</label>
                <label className="cursor-pointer text-[11.5px] text-ink-2 underline underline-offset-4 hover:text-ink">
                  Upload local file
                  <input
                    type="file"
                    className="hidden"
                    onChange={(e) => {
                      const f = e.target.files?.[0];
                      if (f) handleUploadSecretFile(f);
                    }}
                  />
                </label>
              </div>
              {secretBase64 ? (
                <div className="flex items-center justify-between rounded-[2px] border border-line-2 bg-surface px-3 py-2.5 font-mono text-[12px] text-ink-2">
                  <span>Loaded binary/file payload ({Math.round((secretBase64.length * 3) / 4)} bytes)</span>
                  <button
                    type="button"
                    onClick={() => setSecretBase64(null)}
                    className="text-err hover:underline"
                  >
                    Clear
                  </button>
                </div>
              ) : (
                <textarea
                  rows={5}
                  value={secretText}
                  onChange={(e) => setSecretText(e.target.value)}
                  placeholder={"DATABASE_URL=...\nSTRIPE_SECRET=..."}
                  className="w-full rounded-[2px] border border-line-2 bg-surface p-3 font-mono text-[12px] text-ink outline-none focus:border-line-strong"
                />
              )}
            </div>

            <div className="flex justify-end gap-2">
              <button
                type="button"
                disabled={secretSaving}
                onClick={() => setShowAddSecret(false)}
                className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:text-ink"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={secretSaving || !secretPath.trim()}
                onClick={() => void handleSaveSecret()}
                className="h-11 rounded-[2px] border border-cta bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
              >
                {secretSaving ? "Sealing..." : "Seal secret"}
              </button>
            </div>
          </div>
        )}

        <div className="divide-y divide-line">
          {detail.secrets_files.length === 0 ? (
            <div className="px-5 py-6 text-center text-[12.5px] text-ink-3">
              No project secrets sealed yet.
            </div>
          ) : (
            detail.secrets_files.map((f) => (
              <div key={f.path} className="flex items-center justify-between gap-3 px-5 py-2.5">
                <div className="flex items-center gap-3">
                  <span className="font-mono text-[12.5px] text-ink">{f.path}</span>
                  <span className="rounded-[2px] border border-line px-1.5 py-0.5 font-mono text-[11px] text-ink-3">
                    0{(f.mode ?? 0o600).toString(8)}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => void handleDeleteSecret(f.path)}
                  className="inline-flex h-8 items-center gap-1 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-err hover:border-err-line hover:bg-err-bg"
                >
                  <Trash2 className="h-5 w-5" />
                  Remove
                </button>
              </div>
            ))
          )}
        </div>
        </div>
        <p className="mt-2 font-mono text-[11.5px] text-ink-3">
          Sealed write-only files injected into /workspace during template builds. Values are never read back to the browser.
        </p>
      </div>

      {/* Active Boxes for this project */}
      <div className="rounded-[2px] border border-line bg-surface">
        <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
          <h2 className="text-[14px] font-medium text-ink">Boxes</h2>
          <span className="font-mono text-[11.5px] text-ink-3">
            {detail.active_boxes.length} active
          </span>
        </div>
        {detail.active_boxes.length === 0 ? (
          <div className="px-5 py-6 text-center text-[12.5px] text-ink-3">
            No boxes created for this project yet.
          </div>
        ) : (
          <div className="divide-y divide-line">
            {detail.active_boxes.map((b) => (
              <div
                key={b.id}
                onClick={() => onOpenBox(b.id)}
                className="flex cursor-pointer items-center justify-between gap-3 px-5 py-3.5 hover:bg-surface-2"
              >
                <div className="flex items-center gap-2.5">
                  <span
                    className={`h-2 w-2 rounded-full ${
                      b.state === "running" ? "bg-ok-dot" : "bg-ink-3"
                    }`}
                  />
                  <span className="font-mono text-[13px] font-medium text-ink">{b.id}</span>
                  {b.branch && (
                    <span className="font-mono text-[11.5px] text-ink-3">{b.branch}</span>
                  )}
                </div>
                <span className="font-mono text-[12px] text-ink-2">
                  {b.state} · {b.vcpus} vCPU / {(b.mem_mib / 1024).toFixed(0)} GB
                </span>
              </div>
            ))}
          </div>
        )}
      </div>

      {versionToRemove !== null && (
        <RemoveTemplateVersionModal
          project={projectId}
          version={versionToRemove}
          onClose={() => setVersionToRemove(null)}
          onRemoved={() => {
            onNotify(`Removed template v${versionToRemove}`);
            void load();
          }}
        />
      )}

      {/* Delete Project Confirmation Modal */}
      {confirmDelete && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4"
          onMouseDown={(e) => {
            if (e.target === e.currentTarget && !deleting) setConfirmDelete(false);
          }}
        >
          <div className="w-full max-w-[440px] rounded-[2px] border border-line-2 bg-surface p-5">
            <h3 className="text-[15px] font-medium text-ink">Remove project?</h3>
            <p className="mt-2 text-[12.5px] text-ink-2">
              This permanently removes <span className="font-mono text-ink">{projectId}</span>, its
              template box, all template snapshots, and sealed project secrets.
              {detail.active_boxes.length > 0 && (
                <span className="mt-2 block text-err">
                  Remove its {detail.active_boxes.length} active box
                  {detail.active_boxes.length === 1 ? "" : "es"} first.
                </span>
              )}
            </p>
            <div className="mt-5 flex justify-end gap-2">
              <button
                type="button"
                disabled={deleting}
                onClick={() => setConfirmDelete(false)}
                className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:text-ink"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={deleting || detail.active_boxes.length > 0}
                onClick={() => void handleDeleteProject()}
                className="h-11 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] font-medium text-err hover:opacity-90 disabled:opacity-40"
              >
                {deleting ? "Removing..." : "Remove project"}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function RemoveTemplateVersionModal({
  project,
  version,
  onClose,
  onRemoved,
}: {
  project: string;
  version: number;
  onClose: () => void;
  onRemoved: () => void;
}) {
  const [force, setForce] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const remove = async (event: React.SubmitEvent) => {
    event.preventDefault();
    setSubmitting(true);
    setError(null);
    try {
      await api.removeTemplateVersion(project, version, force);
      onRemoved();
      onClose();
    } catch (err) {
      setError(errText(err, "Failed to remove template version"));
    } finally {
      setSubmitting(false);
    }
  };

  const close = () => {
    if (!submitting) onClose();
  };

  return (
    <ModalFrame title={`Remove template v${version}?`} onClose={close}>
      <form className="space-y-4 text-[12.5px] text-ink-2" onSubmit={(event) => void remove(event)}>
        <p>This permanently removes the version and all its builds.</p>
        <label className="flex items-start gap-2">
          <input
            type="checkbox"
            className="mt-1"
            checked={force}
            disabled={submitting}
            onChange={(event) => setForce(event.target.checked)}
          />
          <span>
            Remove even if boxes were forked from this version. Moving or handing off those boxes later may fail.
          </span>
        </label>
        {error && <p role="alert" className="text-err">{error}</p>}
        <div className="flex justify-end gap-2">
          <button
            type="button"
            disabled={submitting}
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={submitting}
            className="h-11 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] font-medium text-err hover:opacity-90 disabled:opacity-40"
          >
            {submitting ? "Removing..." : "Remove version"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
