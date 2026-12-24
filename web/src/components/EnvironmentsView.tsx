import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  Button,
  ComboBox,
  Disclosure,
  DisclosureGroup,
  DisclosurePanel,
  Heading,
  ListBox,
  ListBoxItem,
  Popover,
} from "react-aria-components";
import {
  PixelArrowLeft as ArrowLeft,
  PixelCamera as Camera,
  PixelCheck as Check,
  PixelChevronDown as ChevronDown,
  PixelChevronRight as ChevronRight,
  PixelClose as X,
  PixelExternalLink as ExternalLink,
  PixelLock as Lock,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelSearch as Search,
  PixelShield as Shield,
  PixelTerminal as Terminal,
  PixelSettingsCog as SettingsCog,
  PixelTrash as Trash2,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { ComboInput } from "./ComboInput";
import { RefPicker } from "./RefPicker";
import { asFile, SETUP_SCRIPT, SetupScriptCard } from "./SetupScript";
import {
  api,
  type Box,
  type DoctorCheck,
  type EnvironmentGitHubAccount,
  type GitHubRepo,
  type OpStreamEvent,
  type Environment,
  type EnvironmentDetail,
  rootRepo,
  errText,
} from "../lib/api";
import { DataTable } from "./DataTable";
import { SkeletonLine, Spinner } from "./Loading";
import { useProfiles } from "../lib/hooks";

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

// Installers colour their output for a terminal; this log shows plain text.
const ANSI = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])/g;

/** Joins neighbouring chunks of a stream, so a sequence split between two is whole, then strips. */
function plainLogs(logs: ActiveOperation["logs"]): ActiveOperation["logs"] {
  const joined: ActiveOperation["logs"] = [];
  for (const chunk of logs) {
    const last = joined.at(-1);
    if (last?.stream === chunk.stream) last.text += chunk.text;
    else joined.push({ ...chunk });
  }
  return joined.map((c) => ({ ...c, text: c.text.replace(ANSI, "") }));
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
        <div className="ui-card-header">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2.5">
              {op.running ? (
                <Spinner className="text-accent" />
              ) : (
                <span
                  className={`h-2 w-2 rounded-full ${op.error ? "bg-err" : "bg-ok-dot"}`}
                />
              )}
              <h2 className="truncate text-ui-section font-medium text-ink">{op.title}</h2>
            </div>
            {op.subtitle && (
              <div className="mt-0.5 truncate font-mono text-ui-meta text-ink-3">{op.subtitle}</div>
            )}
          </div>
          <div className="flex items-center gap-2">
            {op.running && op.onCancel && (
              <button
                type="button"
                onClick={op.onCancel}
                className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90"
              >
                Cancel
              </button>
            )}
            <button
              type="button"
              onClick={onClose}
              className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
              title={op.running ? "Close. The operation continues on the machine." : "Close"}
            >
              <X className="h-6 w-6" />
            </button>
          </div>
        </div>

        <div className="flex-1 overflow-y-auto p-5">
          <div className="min-h-[260px] rounded-[2px] bg-surface p-4 font-mono text-ui-meta leading-relaxed text-ink">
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
                {plainLogs(op.logs).map((chunk, i) => (
                  <span key={i} className={chunk.stream === "stderr" ? "text-warn" : "text-ink"}>
                    {chunk.text}
                  </span>
                ))}
              </pre>
            )}
            <div ref={endRef} />
          </div>

          {op.running && (
            <div className="mt-3 text-ui-meta text-ink-3">
              {op.reconnecting && <div className="text-warn">Connection to hutchd lost; reconnecting…</div>}
              <div>Closing this only stops following. The operation continues on the machine.</div>
            </div>
          )}

          {op.checks && op.checks.length > 0 && (
            <div className="mt-4 rounded-[2px] bg-surface">
              <div className="border-b border-line px-4 py-2.5 text-ui-meta font-medium text-ink-3">
                Doctor Checks ({op.checks.length})
              </div>
              <div className="divide-y-2 divide-bg">
                {op.checks.map((c, idx) => (
                  <div key={idx} className="px-4 py-3 text-ui-body">
                    <div className="flex items-center gap-2">
                      <span
                        className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-ui-caption uppercase ${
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
                      <div className="mt-1 font-mono text-ui-meta text-ink-3">Fix: {c.fix}</div>
                    )}
                  </div>
                ))}
              </div>
            </div>
          )}

          {op.error && (
            <div className="mt-4 flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-ui-body text-err">
              <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
              <div className="min-w-0 flex-1">
                <div className="whitespace-pre-wrap break-words">{op.error}</div>
                {op.boxNote && <div className="mt-1 whitespace-pre-wrap break-words text-ink-2">{op.boxNote}</div>}
              </div>
              {op.onRetry && (
                <button
                  type="button"
                  onClick={op.onRetry}
                  className="inline-flex h-11 shrink-0 items-center rounded-[2px] border border-line-strong bg-bg px-4 text-ui-body text-ink hover:bg-surface-2"
                >
                  Retry
                </button>
              )}
            </div>
          )}

          {!op.running && !op.error && op.doneMessage && (
            <div className="mt-4 flex items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-ui-body text-ok">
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
                  className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-strong bg-bg px-4 text-ui-body text-ink hover:bg-surface-2"
                >
                  <Terminal className="h-4 w-4" />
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

const SETUP_MODES = [
  {
    value: "build_snapshot",
    label: "Build & snapshot now",
    desc: "Register, clone remote repo, build .hutch/ (or base image), and snapshot v1 so + Box works immediately.",
  },
  {
    value: "template_box",
    label: "Boot template box",
    desc: "Register and clone into <slug>-template so you can open Console to customize .hutch/ before snapshotting.",
  },
  { value: "register", label: "Register only", desc: "Add the environment record without booting a VM yet." },
] as const;

export function AddEnvironmentModal({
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
    /** A file sealed into the environment before anything is built. */
    secret?: { path: string; text: string } | undefined;
    /** The setup script, committed to a branch the first build uses. */
    setup?: string | undefined;
  }) => Promise<void>;
}) {
  const [repo, setRepo] = useState("");
  // The GitHub account the repository was picked from; "" for a pasted URL,
  // which hutchd links to one that can push.
  const [account, setAccount] = useState("");
  // The environment's own credential profile; "" takes its GitHub account's, else
  // the default one.
  const [profile, setProfile] = useState("");
  const profiles = useProfiles();
  const [sourceTab, setSourceTab] = useState<"github" | "url">("github");
  const [ghLoading, setGhLoading] = useState(true);
  const [ghConnected, setGhConnected] = useState(false);
  const [ghError, setGhError] = useState<string | null>(null);
  const [ghRepos, setGhRepos] = useState<GitHubRepo[]>([]);
  const [pickedMode, setMode] = useState<"build_snapshot" | "template_box" | "register" | null>(null);
  const [setupText, setSetupText] = useState("");
  const [secretPath, setSecretPath] = useState(".env");
  const [secretText, setSecretText] = useState("");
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

  const severalAccounts = new Set(ghRepos.map((r) => r.account)).size > 1;

  const normalized = useMemo(() => previewNormalizedRepo(repo), [repo]);
  // The repository's recipe, asked for once typing stops. Its key says which
  // repository, account and branch an answer is for.
  const [recipe, setRecipe] = useState<{ key: string; checked: boolean; files: string[]; note?: string } | null>(null);
  const checkable = /^github\.com\/[^/]+\/[^/]+$/.test(normalized);
  const ref = refName.trim();
  const recipeKey = [normalized, account, ref].join(" ");
  useEffect(() => {
    if (!checkable) return;
    let stale = false;
    const timer = setTimeout(() => {
      void api
        .checkRecipe(normalized, ref, account)
        .catch((e: unknown) => ({ checked: false, files: [], note: errText(e) }))
        .then((r) => {
          if (!stale) setRecipe({ key: recipeKey, ...r });
        });
    }, 300);
    return () => {
      stale = true;
      clearTimeout(timer);
    };
  }, [checkable, normalized, ref, account, recipeKey]);
  const found = checkable && recipe?.key === recipeKey ? recipe : null;
  const noRecipe = !!found?.checked && found.files.length === 0;
  // Without a recipe a build installs nothing of the environment's, so an agent
  // writing one comes first, unless a mode was chosen by hand.
  const hasScript = !!found?.files.includes(SETUP_SCRIPT);
  // In a template box the agent writes the script, so none is taken here.
  const showSetup = !!found?.checked && pickedMode !== "template_box";
  const setup = showSetup && !hasScript && setupText.trim() ? asFile(setupText) : undefined;
  const mode = pickedMode ?? (noRecipe && !setup ? "template_box" : "build_snapshot");
  const [script, setScript] = useState({ key: "", text: "" });
  useEffect(() => {
    if (!hasScript) return;
    let stale = false;
    void api
      .getRecipeFile(normalized, SETUP_SCRIPT, ref, account)
      .then((f) => f.text, errText)
      .then((text) => {
        if (!stale) setScript({ key: recipeKey, text });
      });
    return () => {
      stale = true;
    };
  }, [hasScript, normalized, ref, account, recipeKey]);
  const checking = checkable && !found;
  const repoKey = (r: GitHubRepo) => `${r.account} ${r.id}`;
  const picked = ghRepos.find((r) => r.account === account && r.id.toLowerCase() === normalized.toLowerCase());
  // What is typed in the repository box. It holds the chosen repository's name
  // once one is picked, which must not narrow the list to that one.
  const [ghSearch, setGhSearch] = useState("");
  const q = ghSearch === picked?.full_name ? "" : ghSearch.trim().toLowerCase();
  const filteredRepos = ghRepos.filter((r) =>
    [r.full_name, r.description, r.account, r.language].some((v) => v?.toLowerCase().includes(q)),
  );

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
        setup,
        secret: secretText && secretPath.trim() ? { path: secretPath.trim(), text: secretText } : undefined,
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
        <div className="ui-card-header">
          <h2 className="text-ui-section font-medium text-ink">Add environment</h2>
          <button
            type="button"
            disabled={busy}
            onClick={onClose}
            className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink disabled:opacity-40"
          >
            <X className="h-6 w-6" />
          </button>
        </div>

        <div className="space-y-4 p-5">
          {/* Source switch: Your GitHub repos vs Custom Git URL */}
          <div className="grid grid-cols-2 overflow-hidden rounded-[2px] border border-line-2">
            <button
              type="button"
              onClick={() => setSourceTab("github")}
              className={`h-11 border-r border-line text-ui-body ${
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
              className={`h-11 text-ui-body ${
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
                <div className="flex items-center gap-2">
                  <div className="ui-field flex min-w-0 flex-1 items-center gap-2.5 border border-line-2 bg-bg px-3">
                    <Search className="h-5 w-5 shrink-0 text-ink-3" />
                    <SkeletonLine width="45%" className="h-[11px]" />
                  </div>
                  <div className="flex h-11 w-11 shrink-0 items-center justify-center text-ink-3">
                    <RefreshCw className="h-6 w-6 opacity-45" />
                  </div>
                </div>
              ) : !ghConnected ? (
                <div className="rounded-[2px] border border-line bg-bg p-4 text-ui-body text-ink-2">
                  GitHub is not connected on <span className="font-mono text-ink">hutchd</span> yet.
                  Sign in on the Agents page, or run{" "}
                  <span className="font-mono text-ink">hutch login gh</span>, to browse your
                  repositories here, or switch to <span className="text-ink">Custom Git URL</span>.
                </div>
              ) : (
                <div className="space-y-2.5">
                  <div className="flex items-center gap-2">
                    <ComboBox
                      aria-label="Repository"
                      menuTrigger="focus"
                      allowsEmptyCollection
                      defaultFilter={() => true}
                      inputValue={ghSearch}
                      onInputChange={setGhSearch}
                      value={picked ? repoKey(picked) : null}
                      onChange={(key) => {
                        const r = ghRepos.find((r) => repoKey(r) === key);
                        if (!r) return;
                        setRepo(r.id);
                        setAccount(r.account);
                        setRefName("");
                        setGhSearch(r.full_name);
                      }}
                      className="group relative min-w-0 flex-1"
                    >
                      <Search className="pointer-events-none absolute top-1/2 left-3 h-5 w-5 -translate-y-1/2 text-ink-3" />
                      <ComboInput placeholder="Search repositories..." className="ui-input w-full pr-10 pl-10" />
                      <Button className="absolute top-0 right-0 flex h-11 w-10 cursor-pointer items-center justify-center text-ink-2 outline-none">
                        <ChevronDown className="h-4 w-4 transition-transform duration-150 group-data-open:rotate-180" />
                      </Button>
                      <Popover
                        placement="bottom start"
                        offset={4}
                        className="w-(--trigger-width) border border-line-2 bg-bg text-ink shadow-lg outline-none"
                      >
                        <ListBox
                          className="max-h-[260px] divide-y divide-line overflow-y-auto outline-none"
                          renderEmptyState={() => (
                            <div className="px-4 py-6 text-center text-ui-body text-ink-3">No matching repositories.</div>
                          )}
                        >
                          {filteredRepos.map((r) => (
                            <ListBoxItem
                              key={repoKey(r)}
                              id={repoKey(r)}
                              textValue={r.full_name}
                              isDisabled={r.registered}
                              className="flex cursor-pointer items-center justify-between gap-3 px-3.5 py-2.5 outline-none select-none data-disabled:cursor-not-allowed data-disabled:opacity-45 data-focused:bg-surface-2 data-hovered:bg-surface-2"
                            >
                              {({ isSelected }) => (
                                <>
                                  <div className="min-w-0 flex-1">
                                    <div className="flex items-center gap-1.5 font-mono text-ui-body font-medium text-ink">
                                      {r.private && <Lock className="h-4 w-4 shrink-0 text-ink-3" />}
                                      <span className="truncate">{r.full_name}</span>
                                    </div>
                                    {r.description && (
                                      <div className="mt-0.5 truncate text-ui-meta text-ink-3">{r.description}</div>
                                    )}
                                  </div>
                                  <div className="flex shrink-0 items-center gap-2 font-mono text-ui-meta text-ink-3">
                                    {r.language && <span>{r.language}</span>}
                                    {severalAccounts && <span className="text-ink-2">{r.account}</span>}
                                    {r.registered ? (
                                      <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 text-ui-caption text-ink-2">
                                        added
                                      </span>
                                    ) : isSelected ? (
                                      <Check className="h-4 w-4 text-accent" />
                                    ) : null}
                                  </div>
                                </>
                              )}
                            </ListBoxItem>
                          ))}
                        </ListBox>
                      </Popover>
                    </ComboBox>
                    <button
                      type="button"
                      onClick={() => void loadGitHubRepos()}
                      className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
                      title="Refresh GitHub repos"
                    >
                      <RefreshCw className="h-6 w-6" />
                    </button>
                  </div>

                  {ghError && (
                    <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
                      {ghError}
                    </div>
                  )}
                </div>
              )}
              {normalized && (
                <div className="mt-2 font-mono text-ui-meta text-ink-3">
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
              <input
                type="text"
                aria-label="Git repository URL"
                autoFocus
                value={repo}
                onChange={(e) => {
                  setRepo(e.target.value);
                  setAccount("");
                  setRefName("");
                }}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && !busy && repo.trim()) void submit();
                }}
                placeholder="https://github.com/owner/repo or git@github.com:owner/repo.git"
                className="ui-input w-full"
              />
              {normalized && (
                <div className="mt-1.5 font-mono text-ui-meta text-ink-3">
                  Environment ID: <span className="text-ink-2">{normalized}</span>
                </div>
              )}
              {ghConnected && !account && (
                <p className="mt-1.5 text-ui-meta text-ink-3">
                  It&apos;s linked to the GitHub account that can push to it, the main one first.
                </p>
              )}
            </div>
          )}

          {profiles.length > 1 && (
            <div>
              <div className="mb-1.5 text-ui-meta font-medium text-ink-2">Credential profile</div>
              <PixelSelect
                ariaLabel="Credential profile"
                value={profile}
                onChange={setProfile}
                options={[
                  { value: "", label: "Its GitHub account's, else the default" },
                  ...profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name })),
                ]}
              />
            </div>
          )}

          <div>
            <div className="mb-1.5 text-ui-meta font-medium text-ink-2">Setup mode</div>
            <PixelSelect
              ariaLabel="Setup mode"
              mono={false}
              value={mode}
              onChange={setMode}
              options={[...SETUP_MODES]}
            />
            {checkable && (
              <p className={`mt-1.5 text-ui-meta ${noRecipe && !setup && mode === "build_snapshot" ? "text-warn" : "text-ink-3"}`}>
                {!found
                  ? "Checking for .hutch/…"
                  : setup
                    ? "Your setup commands go in a pull request; the first build uses its branch."
                    : !found.checked
                    ? `Couldn't check for .hutch/: ${found.note ?? "no answer"}`
                    : !noRecipe
                      ? `Found .hutch/: ${found.files.join(", ")}`
                      : mode === "template_box"
                        ? "No .hutch/ recipe: your default agent will write one in the box."
                        : mode === "build_snapshot"
                          ? "No .hutch/ recipe: the environment's dependencies won't be installed."
                          : "No .hutch/ recipe."}
              </p>
            )}
          </div>

          {/* One section open at a time, so the dialog stays short enough not to scroll. */}
          <DisclosureGroup className="divide-y divide-line rounded-[2px] border border-line bg-bg">
            {showSetup && (
              <Disclosure id="setup">
                <Heading>
                  <Button slot="trigger" className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-3 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink">
                    <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
                    Setup commands ({hasScript ? `found .hutch/${SETUP_SCRIPT}` : "npm install and the like"})
                  </Button>
                </Heading>
                <DisclosurePanel>
                  <div className="p-3 pt-1">
                    {hasScript ? (
                      <pre className="max-h-[110px] overflow-auto rounded-[2px] bg-surface p-3 font-mono text-ui-meta text-ink">
                        {script.key === recipeKey ? script.text : "Loading…"}
                      </pre>
                    ) : (
                      <textarea
                        rows={4}
                        spellCheck={false}
                        aria-label="Setup commands"
                        value={setupText}
                        onChange={(e) => setSetupText(e.target.value)}
                        placeholder={"npm install --prefer-offline\nnpm run db:migrate"}
                        className="ui-textarea block w-full resize-none"
                      />
                    )}
                  </div>
                </DisclosurePanel>
              </Disclosure>
            )}
            <Disclosure id="secrets">
              <Heading>
                <Button slot="trigger" className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-3 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink">
                  <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
                  Secrets ({secretText ? secretPath : ".env and other files"})
                </Button>
              </Heading>
              <DisclosurePanel>
                <div className="space-y-2 p-3 pt-1">
                  <input
                    type="text"
                    aria-label="Relative path in /workspace"
                    value={secretPath}
                    onChange={(e) => setSecretPath(e.target.value)}
                    className="ui-input w-full"
                  />
                  <textarea
                    rows={3}
                    aria-label="Secret file content"
                    value={secretText}
                    onChange={(e) => setSecretText(e.target.value)}
                    placeholder={"DATABASE_URL=...\nSTRIPE_SECRET=..."}
                    className="ui-textarea block w-full resize-none"
                  />
                </div>
              </DisclosurePanel>
            </Disclosure>
            {mode !== "register" && (
            <Disclosure id="build">
              <Heading>
                <Button slot="trigger" className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-3 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink">
                  <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
                  Build overrides (branch, size, image)
                </Button>
              </Heading>
              <DisclosurePanel>
                <div className="grid grid-cols-3 gap-2 p-3 pt-1">
                  <div>
                    <label className="mb-1 block text-ui-meta text-ink-3">
                      Build from
                    </label>
                    <RefPicker
                      key={`${normalized} ${account}`}
                      ariaLabel="Build from"
                      repo={normalized}
                      account={account}
                      value={refName}
                      onChange={setRefName}
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-ui-meta text-ink-3">vCPUs</label>
                    <input
                      type="number"
                      min={1}
                      value={vcpus}
                      onChange={(e) => setVcpus(e.target.value)}
                      placeholder="default"
                      className="ui-input w-full"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-ui-meta text-ink-3">Memory (GB)</label>
                    <input
                      type="number"
                      min={1}
                      value={memGB}
                      onChange={(e) => setMemGB(e.target.value)}
                      placeholder="default"
                      className="ui-input w-full"
                    />
                  </div>
                  <div>
                    <label className="mb-1 block text-ui-meta text-ink-3">Disk (GB)</label>
                    <input
                      type="number"
                      min={10}
                      value={diskGB}
                      onChange={(e) => setDiskGB(e.target.value)}
                      placeholder="default"
                      className="ui-input w-full"
                    />
                  </div>
                  <div className="col-span-2">
                    <label className="mb-1 block text-ui-meta text-ink-3">Base image</label>
                    <input
                      type="text"
                      value={image}
                      onChange={(e) => setImage(e.target.value)}
                      placeholder="default / .hutch/Dockerfile"
                      className="ui-input w-full"
                    />
                  </div>
                </div>
              </DisclosurePanel>
            </Disclosure>
            )}
          </DisclosureGroup>

          {err && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
              {err}
            </div>
          )}

          <div className="flex items-center justify-end gap-2 border-t border-line pt-4">
            <button
              type="button"
              disabled={busy}
              onClick={onClose}
              className="ui-button-secondary px-4 disabled:opacity-40"
            >
              Cancel
            </button>
            <button
              type="button"
              disabled={busy || !repo.trim() || (checking && !pickedMode)}
              onClick={() => void submit()}
              className="ui-button-primary border border-cta px-4 disabled:opacity-45"
            >
              {busy
                ? "Starting..."
                : mode === "register"
                  ? "Register environment"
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

export function EnvironmentsPage({
  loaded,
  environments,
  boxes,
  onAddEnvironment,
  onOpenEnvironment,
  onNewBoxForEnvironment,
}: {
  /** The first fleet load has come back; until then the list is a skeleton. */
  loaded: boolean;
  environments: Environment[];
  boxes: Box[];
  onAddEnvironment: () => void;
  onOpenEnvironment: (environmentId: string) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
}) {
  const profiles = useProfiles();
  const [profileFilter, setProfileFilter] = useState("");
  // With one profile there's nothing to tell apart.
  const showProfiles = profiles.length > 1;
  // A filter whose profile was deleted or renamed shows everything.
  const filter = showProfiles && profiles.some((p) => p.name === profileFilter) ? profileFilter : "";
  const [githubFilter, setGitHubFilter] = useState("");
  const accounts = [...new Set(environments.flatMap((p) => (p.github ? [p.github] : [])))].sort();
  // A filter whose account no environment uses any more shows everything.
  // "-" is the environments with no account; a GitHub login can't start with a hyphen.
  const github = githubFilter === "-" || accounts.includes(githubFilter) ? githubFilter : "";
  const shown = environments.filter((p) => (!filter || p.box_profile === filter) && (!github || (p.github || "-") === github));
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">Environments</h1>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {accounts.length > 0 && (
            <div className="w-[200px]">
              <PixelSelect
                ariaLabel="Filter by GitHub account"
                value={github}
                onChange={setGitHubFilter}
                options={[{ value: "", label: "All GitHub accounts" }, ...accounts.map((a) => ({ value: a, label: a })), { value: "-", label: "None" }]}
              />
            </div>
          )}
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
            onClick={onAddEnvironment}
            className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4"
          >
            <Plus className="h-4 w-4" />
            Add environment
          </button>
        </div>
      </div>

      <DataTable
        columns={[
          { header: "Environment" },
          { header: "Repository" },
          { header: "GitHub" },
        ...(showProfiles ? [{ header: "Profile" }] : []),
          { header: "Template" },
          { header: "Secrets" },
          { header: "Active boxes" },
          { header: "Action", right: true },
        ]}
        loading={!loaded}
        empty={
        environments.length === 0 ? (
        <>
        No environments registered yet. Click{" "}
        <button type="button" onClick={onAddEnvironment} className="text-ink underline underline-offset-4">
        Add environment
        </button>{" "}
        or run <span className="font-mono">hutch init</span> inside a repo.
        </>
        ) : shown.length === 0 ? (
        <>No environments match these filters.</>
        ) : null
        }
      >
        {shown.map((p) => {
          const count =
            p.active_boxes ??
            boxes.filter((b) => b.environment === p.id && b.kind !== "version" && b.kind !== "template")
              .length;
          const hasTemplate = (p.latest_version ?? 0) > 0;
          return (
            <tr
              key={p.id}
              onClick={() => onOpenEnvironment(p.id)}
              className="cursor-pointer hover:bg-surface-2"
            >
              <td className="font-mono font-medium text-ink">{p.name || p.slug}</td>
              <td className="font-mono text-ui-body text-ink-2">{rootRepo(p) || "—"}</td>
              <td className="font-mono text-ui-body whitespace-nowrap text-ink-2">{p.github || "—"}</td>
              {showProfiles && (
                <td className="font-mono text-ui-meta">
                  <span className="rounded-[2px] border border-line-2 bg-bg px-2 py-0.5 text-ink-2">
                    {p.box_profile}
                  </span>
                  {!p.profile && (
                    <div className="mt-1 whitespace-nowrap text-ink-3">
                      {p.profile_from === "github" ? `follows ${p.github}` : "follows default"}
                    </div>
                  )}
                </td>
              )}
              <td className="font-mono text-ui-meta">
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
              <td className="font-mono text-ui-meta text-ink-2">
                {(p.secrets_count ?? 0) > 0
                  ? `${p.secrets_count} file${p.secrets_count === 1 ? "" : "s"}`
                  : "—"}
              </td>
              <td className="font-mono text-ui-body text-ink-2">{count}</td>
              <td className="text-right" onClick={(e) => e.stopPropagation()}>
                <div className="inline-flex items-center gap-2">
                  {hasTemplate ? (
                    <button
                      type="button"
                      onClick={() => onNewBoxForEnvironment(p.id)}
                      className="inline-flex ui-button-secondary items-center gap-1 px-4"
                    >
                      <Plus className="h-4 w-4" />
                      Box
                    </button>
                  ) : (
                    <button
                      type="button"
                      onClick={() => onOpenEnvironment(p.id)}
                      className="inline-flex ui-button-secondary items-center gap-1 px-4"
                    >
                      <SettingsCog className="h-4 w-4" />
                      Setup
                    </button>
                  )}
                </div>
              </td>
            </tr>
          );
        })}
      </DataTable>
    </div>
  );
}

/**
 * EnvironmentGitHubCard shows and changes the GitHub account an environment's boxes use.
 */
function EnvironmentGitHubCard({
  environment,
  refreshSeq,
  onChanged,
  onNotify,
}: {
  environment: Environment;
  refreshSeq: number;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [accounts, setAccounts] = useState<EnvironmentGitHubAccount[] | null>(null);
  const [saving, setSaving] = useState(false);
  useEffect(() => {
    let live = true;
    api.environmentGitHubAccounts(environment.id).then(
      (res) => live && setAccounts(res.accounts),
      () => live && setAccounts([]),
    );
    return () => {
      live = false;
    };
  }, [environment.id, refreshSeq]);
  // Those that can see the repository, and the one it has.
  const usable = (accounts ?? []).filter((a) => a.access !== "none" || a.login === environment.github);
  const current = accounts?.find((a) => a.login === environment.github);

  const change = async (next: string) => {
    if (saving || next === (environment.github ?? "")) return;
    setSaving(true);
    try {
      await api.setEnvironmentGitHub(environment.id, next);
      onNotify(next ? `${environment.slug} uses the GitHub account ${next}` : `${environment.slug} has no GitHub account`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="flex flex-wrap items-center justify-between gap-4 rounded-[2px] bg-surface px-5 py-4">
      <div className="min-w-0 flex-1">
        <h2 className="text-ui-section font-medium text-ink">GitHub account</h2>
        <p className="mt-1 text-ui-meta text-ink-3">
          Its boxes clone, push and commit as this account. Running boxes switch at once, sleeping ones when they wake.
        </p>
        {!environment.github && (
          <p className="mt-1 text-ui-meta text-warn">
            Without one, its boxes can&apos;t push or clone private repositories.
          </p>
        )}
        {(current?.access === "none" || current?.access === "read") && (
          <p className="mt-1 text-ui-meta text-warn">
            {current.login} {current.access === "none" ? "can't see this repository" : "can read this repository but not push to it"}.
          </p>
        )}
      </div>
      <div className="w-[280px] max-w-full">
        <PixelSelect
          ariaLabel="GitHub account"
          value={environment.github ?? ""}
          onChange={(v) => void change(v)}
          options={[
            { value: "", label: accounts?.length === 0 ? "None signed in" : "None" },
            // Until they load, the one it has.
            ...(accounts === null && environment.github ? [{ value: environment.github, label: environment.github }] : []),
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
 * EnvironmentProfileCard shows and changes the credential profile an environment's
 * boxes take. It's hidden while there is only one profile to take.
 */
function EnvironmentProfileCard({
  environment,
  refreshSeq,
  onChanged,
  onNotify,
}: {
  environment: Environment;
  refreshSeq: number;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const profiles = useProfiles(refreshSeq);
  const [saving, setSaving] = useState(false);
  if (profiles.length <= 1) return null;

  const change = async (next: string) => {
    if (saving || next === (environment.profile ?? "")) return;
    setSaving(true);
    try {
      await api.setEnvironmentProfile(environment.id, next);
      onNotify(next ? `${environment.slug} takes the profile ${next}` : `${environment.slug} has no profile of its own`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <div className="flex flex-wrap items-center justify-between gap-4 rounded-[2px] bg-surface px-5 py-4">
      <div className="min-w-0 flex-1">
        <h2 className="text-ui-section font-medium text-ink">Credential profile</h2>
        <p className="mt-1 text-ui-meta text-ink-3">
          New boxes and template builds take this profile&apos;s logins. Existing boxes keep theirs.
        </p>
        {!environment.profile && (
          <p className="mt-1 text-ui-meta text-ink-3">
            They take {environment.box_profile},{" "}
            {environment.profile_from === "github" ? `from its GitHub account ${environment.github}` : "the default"}.
          </p>
        )}
      </div>
      <div className="w-[280px] max-w-full">
        <PixelSelect
          ariaLabel="Credential profile"
          value={environment.profile ?? ""}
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

/** A build's ref in words: "remote" and "head" are the API's names for these two. */
const refLabel = (ref: string) =>
  !ref || ref === "remote" ? "default branch" : ref === "head" ? "template box's commit" : ref;

export function EnvironmentDetailPage({
  environmentId,
  onBack,
  onOpenBox,
  onOpenBoxConsole,
  onNewBoxForEnvironment,
  onRunOperation,
  onDeleted,
  onEnvironmentChanged,
  onNotify,
  refreshSeq,
}: {
  environmentId: string;
  onBack: () => void;
  onOpenBox: (boxId: string) => void;
  onOpenBoxConsole: (box: Box) => void;
  onNewBoxForEnvironment: (environmentId: string) => void;
  onRunOperation: (
    title: string,
    subtitle: string,
    endpoint: string,
    body: Record<string, unknown>,
    opts?: { onDone?: ((ev: OpStreamEvent) => void) | undefined},
  ) => void;
  onDeleted: () => void;
  /** The environment's settings changed: reload the environments list. */
  onEnvironmentChanged: () => void;
  onNotify: (msg: string) => void;
  refreshSeq: number;
}) {
  const [detail, setDetail] = useState<EnvironmentDetail | null>(null);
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
      const d = await api.getEnvironmentDetail(environmentId);
      setDetail(d);
    } catch (e) {
      setError(errText(e));
    } finally {
      setLoading(false);
    }
  }, [environmentId]);

  useEffect(() => {
    void load();
  }, [load, refreshSeq]);

  const effectiveRef =
    refTarget === "remote" ? "remote" : refTarget === "head" ? "head" : customRef.trim();
  const label = detail?.environment.slug ?? environmentId;
  const endpoint = `/v1/environments/${encodeURIComponent(environmentId)}`;

  const handleOpenTemplateShell = () => {
    if (detail?.template_box && detail.template_box.state === "running") {
      onOpenBoxConsole(detail.template_box);
      return;
    }
    onRunOperation(
      "Boot template box",
      label,
      `${endpoint}/template-box`,
      {},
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
      `${label} (${refLabel(effectiveRef)})`,
      `${endpoint}/template-build`,
      { ref: effectiveRef || undefined },
      {
        onDone: () => {
          void load();
        },
      },
    );
  };

  const handleSnapshot = (ref = effectiveRef) => {
    onRunOperation(
      "Snapshot template",
      `${label} (${refLabel(ref)})`,
      `${endpoint}/template-snapshot`,
      { ref: ref || undefined },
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
      `${label} (${refLabel(effectiveRef)})`,
      `${endpoint}/doctor`,
      { ref: effectiveRef || undefined },
      {
        onDone: () => {
          void load();
        },
      },
    );
  };

  const handleDeleteEnvironment = async () => {
    setDeleting(true);
    try {
      await api.deleteEnvironment(environmentId);
      onNotify(`Removed ${label}`);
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
      await api.upsertEnvironmentSecret({
        environment: environmentId,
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
      await api.deleteEnvironmentSecret(environmentId, filePath);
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
            className="mb-3 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink"
          >
            <ArrowLeft className="h-4 w-4" />
            Environments
          </button>
          <div role="status" aria-label="Loading environment" className="flex flex-wrap items-start justify-between gap-4">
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
        <div className="rounded-[2px] bg-surface p-5 space-y-3">
          <SkeletonLine width="140px" className="h-[13px]" />
          <SkeletonLine width="70%" className="h-[11px] opacity-70" />
          <SkeletonLine width="52%" className="h-[11px] opacity-70" />
        </div>
        <div className="rounded-[2px] bg-surface p-5 space-y-3">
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
          className="mb-4 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink"
        >
          <ArrowLeft className="h-4 w-4" />
          Environments
        </button>
        <div className="rounded-[2px] border border-err-line bg-err-bg p-6 text-ui-body text-err">
          {error || `Environment ${environmentId} not found.`}
        </div>
      </div>
    );
  }

  const latest = detail.templates.at(0);
  const peaks = detail.environment.peaks;

  return (
    <div className="w-full space-y-6">
      <div>
        <button
          type="button"
          onClick={onBack}
          className="mb-3 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink"
        >
          <ArrowLeft className="h-4 w-4" />
          Environments
        </button>

        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="break-all font-mono text-ui-title font-medium leading-none tracking-[-0.01em] text-ink">
                {detail.environment.name || detail.environment.slug}
              </h1>
              <span className="rounded-[2px] border border-line-2 px-2 py-0.5 font-mono text-ui-meta text-ink-2">
                {rootRepo(detail.environment) || detail.environment.slug}
              </span>
              <a
                href={`https://${rootRepo(detail.environment)}`}
                target="_blank"
                rel="noreferrer"
                className="inline-flex items-center gap-1 text-ui-meta text-ink-3 hover:text-ink"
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
              onClick={() => onNewBoxForEnvironment(environmentId)}
              title={!latest ? "Snapshot a template version first" : "Create a new box from this environment"}
              className="inline-flex ui-button-primary items-center gap-1.5 border border-cta pl-3.5 pr-4 leading-none disabled:opacity-40"
            >
              <Plus className="h-4 w-4 shrink-0" />
              New box
            </button>
            <button
              type="button"
              onClick={handleOpenTemplateShell}
              className="inline-flex h-11 shrink-0 items-center gap-1.5 px-3 text-ui-body font-medium leading-none rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
            >
              <Terminal className="h-6 w-6" />
              Template shell
            </button>
            <button
              type="button"
              onClick={handleBuild}
              className="inline-flex h-11 shrink-0 items-center gap-1.5 px-3 text-ui-body font-medium leading-none rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
            >
              <Play className="h-6 w-6" />
              Build
            </button>
            <button
              type="button"
              onClick={() => handleSnapshot()}
              className="inline-flex h-11 shrink-0 items-center gap-1.5 px-3 text-ui-body font-medium leading-none rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
            >
              <Camera className="h-6 w-6" />
              Snapshot
            </button>
            <button
              type="button"
              onClick={handleDoctor}
              className="inline-flex h-11 shrink-0 items-center gap-1.5 px-3 text-ui-body font-medium leading-none rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
            >
              <Shield className="h-6 w-6" />
              Doctor
            </button>
            <button
              type="button"
              onClick={() => setConfirmDelete(true)}
              className="inline-flex h-11 shrink-0 items-center gap-1.5 px-3 text-ui-body font-medium leading-none rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err"
            >
              <Trash2 className="h-6 w-6" />
              Remove
            </button>
          </div>
        </div>
      </div>

      {/* Build source selector & status strip */}
      <div className="grid grid-cols-1 divide-y-2 divide-bg rounded-[2px] bg-surface lg:grid-cols-[1.4fr_1fr_1fr] lg:divide-x-2 lg:divide-y-0">
        <div className="px-5 py-3.5">
          <div className="text-ui-meta text-ink-3">Build from</div>
          <div className="mt-2 grid w-full grid-cols-[1fr_1.4fr_1.1fr] divide-x divide-line rounded-[2px] border border-line bg-bg">
            {(
              [
                { id: "remote", label: "Default" },
                { id: "head", label: "Template box" },
                { id: "custom", label: "Other ref" },
              ] as const
            ).map((opt) => (
              <button
                key={opt.id}
                type="button"
                onClick={() => setRefTarget(opt.id)}
                className={`h-9.5 px-1 font-mono text-ui-body whitespace-nowrap transition-colors ${
                  refTarget === opt.id
                    ? "bg-accent-bg font-medium text-ink"
                    : "text-ink-2 hover:bg-surface-2 hover:text-ink"
                }`}
              >
                {opt.label}
              </button>
            ))}
          </div>
          {/* Always there, so its list is loaded by the time it's shown. */}
          <div className={refTarget === "custom" ? "mt-2" : "hidden"}>
            <RefPicker key={environmentId} ariaLabel="Build from" repo={rootRepo(detail.environment)} value={customRef} onChange={setCustomRef} />
          </div>
        </div>

        <div className="px-5 py-3.5">
          <div className="text-ui-meta text-ink-3">Template box</div>
          {detail.template_box ? (
            <div className="mt-2 min-w-0">
              <div className="flex items-center gap-2 font-mono text-ui-body text-ink">
                <span
                  className={`h-2 w-2 rounded-full ${
                    detail.template_box.state === "running" ? "bg-ok-dot" : "bg-ink-3"
                  }`}
                />
                {detail.template_box.id}
              </div>
              <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
                {detail.template_box.state} · {detail.template_box.vcpus} vCPU /{" "}
                {(detail.template_box.mem_mib / 1024).toFixed(0)} GB
              </div>
            </div>
          ) : (
            <div className="mt-2">
              <div className="flex items-center gap-2 font-mono text-ui-body text-ink-2">
                <span className="h-2 w-2 rounded-full bg-line-2" />
                none
              </div>
              <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
                boots on Template shell or Build
              </div>
            </div>
          )}
        </div>

        <div className="px-5 py-3.5">
          <div className="text-ui-meta text-ink-3">Last build peak usage</div>
          {peaks && (peaks.mem_mib || peaks.cpus) ? (
            <div className="mt-2">
              <div className="font-mono text-ui-body text-ink">
                {((peaks.mem_mib ?? 0) / 1024).toFixed(1)} GB RAM · {(peaks.cpus ?? 0).toFixed(1)}{" "}
                vCPU
              </div>
              <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
                of {peaks.of_vcpus ?? "—"} vCPU / {((peaks.of_mib ?? 0) / 1024).toFixed(0)} GB
              </div>
            </div>
          ) : (
            <div className="mt-2">
              <div className="font-mono text-ui-body text-ink-2">none</div>
              <div className="mt-0.5 font-mono text-ui-meta text-ink-3">
                no verified build yet
              </div>
            </div>
          )}
        </div>
      </div>

      <EnvironmentGitHubCard
        environment={detail.environment}
        refreshSeq={refreshSeq}
        onChanged={async () => {
          onEnvironmentChanged();
          await load();
        }}
        onNotify={onNotify}
      />
      <EnvironmentProfileCard
        environment={detail.environment}
        refreshSeq={refreshSeq}
        onChanged={async () => {
          onEnvironmentChanged();
          await load();
        }}
        onNotify={onNotify}
      />

      {/* Template Versions */}
      <div className="rounded-[2px] bg-surface">
        <div className="flex items-center justify-between border-b border-line px-4 py-3.5">
          <h2 className="text-ui-section font-medium text-ink">Template versions</h2>
          <span className="font-mono text-ui-meta text-ink-3">{detail.templates.length} stored</span>
        </div>
        <DataTable
          columns={[
            { header: "Version" },
            { header: "Commit" },
            { header: "Size" },
            { header: "Image" },
            { header: "Secrets" },
            { header: "Created", right: true },
            { header: "Actions", srOnly: true },
          ]}
          density="compact"
          bordered={false}
          empty={
          detail.templates.length === 0 ? (
          <>
          No template snapshots yet. Click <span className="text-ink-2">Snapshot</span> above to build and freeze v1.
          </>
          ) : null
          }
        >
          {detail.templates.map((t, i) => (
            <tr key={t.version} className="hover:bg-surface-2">
              <td className="font-mono font-medium text-ink">
                v{t.version}
                {i === 0 && (
                  <span className="ml-2 rounded-[2px] border border-ok-line bg-ok-bg px-1.5 py-0.5 text-ui-caption text-ok">
                    latest
                  </span>
                )}
              </td>
              <td className="font-mono text-ui-meta text-ink-2">
                {t.commits?.["."] ? t.commits["."].slice(0, 12) : "—"}
              </td>
              <td className="font-mono text-ui-meta text-ink-2">
                {t.vcpus} vCPU / {(t.mem_mib / 1024).toFixed(0)} GB
              </td>
              <td className="font-mono text-ui-meta text-ink-3">
                {t.image || "default"}
              </td>
              <td className="font-mono text-ui-meta text-ink-3">
                {t.secrets ? t.secrets.slice(0, 12) : "none"}
              </td>
              <td className="text-right font-mono text-ui-meta text-ink-2">
                {new Date(t.created).toLocaleString(undefined, {
                  day: "numeric",
                  month: "short",
                  hour: "2-digit",
                  minute: "2-digit",
                })}
              </td>
              <td className="text-right">
                {i > 0 && (
                  <button
                    type="button"
                    aria-label={`Remove template v${t.version}`}
                    onClick={() => setVersionToRemove(t.version)}
                    className="inline-flex h-11 w-11 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err"
                  >
                    <Trash2 className="h-6 w-6" />
                  </button>
                )}
              </td>
            </tr>
          ))}
        </DataTable>
      </div>

      <SetupScriptCard key={environmentId} repo={rootRepo(detail.environment)} onBuild={handleSnapshot} />

      {/* Sealed Environment Secrets */}
      <div>
        <div className="rounded-[2px] bg-surface">
          <div className="ui-card-header">
            <h2 className="text-ui-section font-medium text-ink">Environment secrets</h2>
            <button
              type="button"
              onClick={() => setShowAddSecret((v) => !v)}
              className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5"
            >
              <Plus className="h-4 w-4" />
              {showAddSecret ? "Cancel" : "Add / update file"}
            </button>
          </div>

        {showAddSecret && (
          <div className="space-y-3 border-b border-line bg-bg p-5">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
              <div className="sm:col-span-2">
                <label className="mb-1 block text-ui-meta text-ink-3">
                  Relative path in /workspace
                </label>
                <input
                  type="text"
                  value={secretPath}
                  onChange={(e) => setSecretPath(e.target.value)}
                  placeholder=".env or config/secrets.json"
                  className="ui-input w-full"
                />
              </div>
              <div>
                <label className="mb-1 block text-ui-meta text-ink-3">File mode (octal)</label>
                <input
                  type="text"
                  value={secretMode}
                  onChange={(e) => setSecretMode(e.target.value)}
                  placeholder="0600"
                  className="ui-input w-full"
                />
              </div>
            </div>

            <div>
              <div className="mb-1 flex items-center justify-between">
                <label className="text-ui-meta text-ink-3">Secret file content</label>
                <label className="cursor-pointer text-ui-meta text-ink-2 underline underline-offset-4 hover:text-ink">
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
                <div className="flex items-center justify-between rounded-[2px] border border-line-2 bg-surface px-3 py-2.5 font-mono text-ui-meta text-ink-2">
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
                  className="ui-textarea w-full"
                />
              )}
            </div>

            <div className="flex justify-end gap-2">
              <button
                type="button"
                disabled={secretSaving}
                onClick={() => setShowAddSecret(false)}
                className="ui-button-secondary px-4"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={secretSaving || !secretPath.trim()}
                onClick={() => void handleSaveSecret()}
                className="ui-button-primary border border-cta px-4 disabled:opacity-45"
              >
                {secretSaving ? "Sealing..." : "Seal secret"}
              </button>
            </div>
          </div>
        )}

        <div className="divide-y-2 divide-bg">
          {detail.secrets_files.length === 0 ? (
            <div className="px-5 py-6 text-center text-ui-body text-ink-3">
              No environment secrets sealed yet.
            </div>
          ) : (
            detail.secrets_files.map((f) => (
              <div key={f.path} className="flex items-center justify-between gap-3 px-5 py-2.5">
                <div className="flex items-center gap-3">
                  <span className="font-mono text-ui-body text-ink">{f.path}</span>
                  <span className="rounded-[2px] border border-line px-1.5 py-0.5 font-mono text-ui-caption text-ink-3">
                    0{(f.mode ?? 0o600).toString(8)}
                  </span>
                </div>
                <button
                  type="button"
                  onClick={() => { if (window.confirm(`Remove secret ${f.path}?`)) void handleDeleteSecret(f.path); }}
                  aria-label={`Remove secret ${f.path}`}
                  title={`Remove secret ${f.path}`}
                  className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-err-line hover:bg-err-bg hover:text-err"
                >
                  <Trash2 className="h-6 w-6" />
                </button>
              </div>
            ))
          )}
        </div>
        </div>
        <p className="mt-2 font-mono text-ui-meta text-ink-3">
          Sealed write-only files injected into /workspace during template builds. Values are never read back to the browser.
        </p>
      </div>

      {/* Active Boxes for this environment */}
      <div className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <h2 className="text-ui-section font-medium text-ink">Boxes</h2>
          <span className="font-mono text-ui-meta text-ink-3">
            {detail.active_boxes.length} active
          </span>
        </div>
        {detail.active_boxes.length === 0 ? (
          <div className="px-5 py-6 text-center text-ui-body text-ink-3">
            No boxes created for this environment yet.
          </div>
        ) : (
          <div className="divide-y-2 divide-bg">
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
                  <span className="font-mono text-ui-body font-medium text-ink">{b.id}</span>
                  {b.branch && (
                    <span className="font-mono text-ui-meta text-ink-3">{b.branch}</span>
                  )}
                </div>
                <span className="font-mono text-ui-meta text-ink-2">
                  {b.state} · {b.vcpus} vCPU / {(b.mem_mib / 1024).toFixed(0)} GB
                </span>
              </div>
            ))}
          </div>
        )}
      </div>

      {versionToRemove !== null && (
        <RemoveTemplateVersionModal
          environment={environmentId}
          version={versionToRemove}
          onClose={() => setVersionToRemove(null)}
          onRemoved={() => {
            onNotify(`Removed template v${versionToRemove}`);
            void load();
          }}
        />
      )}

      {/* Delete Environment Confirmation Modal */}
      {confirmDelete && (
        <div
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4"
          onMouseDown={(e) => {
            if (e.target === e.currentTarget && !deleting) setConfirmDelete(false);
          }}
        >
          <div className="w-full max-w-[440px] rounded-[2px] border border-line-2 bg-surface p-5">
            <h3 className="text-ui-section font-medium text-ink">Remove environment?</h3>
            <p className="mt-2 text-ui-body text-ink-2">
              This permanently removes <span className="font-mono text-ink">{label}</span>, its
              template box, all template snapshots, and sealed environment secrets.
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
                className="ui-button-secondary px-4"
              >
                Cancel
              </button>
              <button
                type="button"
                disabled={deleting || detail.active_boxes.length > 0}
                onClick={() => void handleDeleteEnvironment()}
                className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90 disabled:opacity-40"
              >
                {deleting ? "Removing..." : "Remove environment"}
              </button>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}

function RemoveTemplateVersionModal({
  environment,
  version,
  onClose,
  onRemoved,
}: {
  environment: string;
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
      await api.removeTemplateVersion(environment, version, force);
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
      <form className="space-y-4 text-ui-body text-ink-2" onSubmit={(event) => void remove(event)}>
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
            className="ui-button-secondary px-4"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={submitting}
            className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90 disabled:opacity-40"
          >
            {submitting ? "Removing..." : "Remove version"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
