import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  PixelBox,
  PixelCamera as Camera,
  PixelClose as X,
  PixelFolder as FolderGit2,
  PixelKey as KeyRound,
  PixelLogOut as LogOut,
  PixelMenu as Menu,
  PixelMoon as Moon,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelSearch as Search,
  PixelServer as Server,
  PixelSignal as Activity,
  PixelSliders as SlidersHorizontal,
  PixelSparkles as Sparkles,
  PixelSun as Sun,
} from "./components/PixelIcons";
import {
  api,
  type AgentInfo,
  type Box,
  type OpStreamEvent,
  type Project,
  type SessionInfo,
  type Snapshot,
  type SSEEvent,
  type Thread,
  type Worker,
} from "./lib/api";
import { applyTheme, loadTheme, type Theme } from "./lib/theme";
import { UserLayerPage } from "./components/UserLayerPage";
import { BoxDetailPage } from "./components/BoxDetailPage";
import { BoxList } from "./components/BoxList";
import { ConsoleDrawer } from "./components/ConsoleDrawer";
import { ExecDrawer, MoveModal, ResizeModal } from "./components/BoxOps";
import { FileBrowser } from "./components/FileBrowser";
import { GitView } from "./components/GitView";
import {
  AddMachineModal,
  CreateBoxModal,
  CreateKeyModal,
  DeleteBoxModal,
  ForkModal,
  RestoreSnapshotModal,
  ShortcutsModal,
} from "./components/Modals";
import { PromptDrawer } from "./components/PromptDrawer";
import {
  AddProjectModal,
  OperationLogDrawer,
  ProjectDetailPage,
  ProjectsPage,
  type ActiveOperation,
} from "./components/ProjectsView";
import {
  AgentsPage,
  APIKeysPage,
  ConfigPage,
  EventsPage,
  MachinesPage,
  SnapshotsPage,
  type EventRow,
} from "./components/SecondaryPages";

type Route =
  | { page: "boxes" }
  | { page: "box"; id: string }
  | { page: "git"; id: string; wt?: string }
  | { page: "files"; id: string }
  | { page: "snapshots" }
  | { page: "machines" }
  | { page: "projects" }
  | { page: "project"; id: string }
  | { page: "keys" }
  | { page: "agents" }
  | { page: "user-layer" }
  | { page: "events" }
  | { page: "config" };

function parseHashRoute(): { route: Route; loginCode?: string } {
  const raw = window.location.hash.replace(/^#/, "");
  if (raw.startsWith("/login")) {
    const qs = raw.includes("?") ? raw.slice(raw.indexOf("?") + 1) : "";
    const code = new URLSearchParams(qs).get("code") ?? undefined;
    return { route: { page: "boxes" }, loginCode: code };
  }
  const path = raw.split("?")[0] || "/boxes";
  const parts = path.split("/").filter(Boolean);
  if (parts[0] === "boxes" && parts[1]) {
    const id = decodeURIComponent(parts[1]);
    // #/boxes/<id>/diff is the page's old address.
    if (parts[2] === "git" || parts[2] === "diff") {
      const wt = new URLSearchParams(raw.split("?")[1] ?? "").get("wt") || undefined;
      return { route: { page: "git", id, wt } };
    }
    if (parts[2] === "files") return { route: { page: "files", id } };
    return { route: { page: "box", id } };
  }
  if (parts[0] === "projects" && parts[1]) {
    return { route: { page: "project", id: decodeURIComponent(parts[1]) } };
  }
  switch (parts[0]) {
    case "snapshots":
      return { route: { page: "snapshots" } };
    case "machines":
      return { route: { page: "machines" } };
    case "projects":
      return { route: { page: "projects" } };
    case "keys":
      return { route: { page: "keys" } };
    case "agents":
      return { route: { page: "agents" } };
    case "user-layer":
      return { route: { page: "user-layer" } };
    case "events":
      return { route: { page: "events" } };
    case "config":
      return { route: { page: "config" } };
    default:
      return { route: { page: "boxes" } };
  }
}

function routeToHash(r: Route): string {
  switch (r.page) {
    case "boxes":
      return "#/boxes";
    case "box":
      return `#/boxes/${encodeURIComponent(r.id)}`;
    case "git":
      return `#/boxes/${encodeURIComponent(r.id)}/git${r.wt ? `?${new URLSearchParams({ wt: r.wt }).toString()}` : ""}`;
    case "files":
      return `#/boxes/${encodeURIComponent(r.id)}/files`;
    case "project":
      return `#/projects/${encodeURIComponent(r.id)}`;
    default:
      return `#/${r.page}`;
  }
}

function HutchWordmark({ className = "h-7 w-auto" }: { className?: string }) {
  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 1184 300"
      fill="currentColor"
      role="img"
      aria-label="hutch"
      className={className}
    >
      <path d="M0 0H61V79H192V115H225V300H164V137H61V300H0Z" />
      <path d="M271 79H332V239H432V79H493V266H460V300H303V266H271Z" />
      <path d="M565 23H625V79H705V137H625V239H686V300H597V266H565V137H522V79H565Z" />
      <path d="M767 79H930V137H793V239H925V300H766V266H734V115H767Z" />
      <path d="M973 0H1034V79H1149V115H1183V300H1122V137H1034V300H973Z" />
    </svg>
  );
}

export function App() {
  const [theme, setTheme] = useState<Theme>(() => loadTheme());
  const [session, setSession] = useState<SessionInfo | null>(null);
  const [authChecking, setAuthChecking] = useState(true);
  const [tokenInput, setTokenInput] = useState("");
  const [authError, setAuthError] = useState<string | null>(null);

  const [route, setRoute] = useState<Route>(() => parseHashRoute().route);
  const [version, setVersion] = useState("");
  const [boxes, setBoxes] = useState<Box[]>([]);
  const [workers, setWorkers] = useState<Worker[]>([]);
  const [projects, setProjects] = useState<Project[]>([]);
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [sseLive, setSseLive] = useState(false);
  const [eventsPaused, setEventsPaused] = useState(false);
  const [eventLog, setEventLog] = useState<EventRow[]>([]);

  const [boxFilter, setBoxFilter] = useState("");
  const [mobileNavOpen, setMobileNavOpen] = useState(false);

  // Overlays
  const [consoleState, setConsoleState] = useState<{ open: boolean; box?: Box; thread?: number }>({ open: false });
  const [promptOpen, setPromptOpen] = useState(false);
  const [createBoxProject, setCreateBoxProject] = useState<string | null>(null);
  const [showCreateBox, setShowCreateBox] = useState(false);
  const [showAddProject, setShowAddProject] = useState(false);
  const [activeOp, setActiveOp] = useState<ActiveOperation | null>(null);
  const [projectRefreshSeq, setProjectRefreshSeq] = useState(0);
  const [forkTarget, setForkTarget] = useState<Box | null>(null);
  const [restoreTarget, setRestoreTarget] = useState<Snapshot | null>(null);
  const [deleteTarget, setDeleteTarget] = useState<Box | null>(null);
  const [createKeyBox, setCreateKeyBox] = useState<string | undefined>(undefined);
  const [showCreateKey, setShowCreateKey] = useState(false);
  const [showAddMachine, setShowAddMachine] = useState(false);
  const [keyRefreshSeq, setKeyRefreshSeq] = useState(0);
  const [showShortcuts, setShowShortcuts] = useState(false);
  const [execBox, setExecBox] = useState<Box | null>(null);
  const [resizeBox, setResizeBox] = useState<Box | null>(null);
  const [moveBox, setMoveBox] = useState<Box | null>(null);
  const [toast, setToast] = useState<string | null>(null);

  const toastTimerRef = useRef<number | null>(null);
  const eventsPausedRef = useRef(eventsPaused);
  eventsPausedRef.current = eventsPaused;

  const notify = useCallback((msg: string) => {
    setToast(msg);
    if (toastTimerRef.current) window.clearTimeout(toastTimerRef.current);
    toastTimerRef.current = window.setTimeout(() => setToast(null), 2800);
  }, []);

  const navigate = useCallback((next: Route) => {
    setRoute(next);
    setMobileNavOpen(false);
    const targetHash = routeToHash(next);
    if (window.location.hash !== targetHash) {
      window.location.hash = targetHash;
    }
  }, []);

  useEffect(() => {
    applyTheme(theme);
  }, [theme]);

  useEffect(() => {
    const onHash = () => {
      const parsed = parseHashRoute();
      if (!parsed.loginCode) setRoute(parsed.route);
    };
    window.addEventListener("hashchange", onHash);
    return () => window.removeEventListener("hashchange", onHash);
  }, []);

  // Bootstrap session: exchange one-time `hutch web` code if present, else check existing HttpOnly cookie.
  useEffect(() => {
    let cancelled = false;
    const init = async () => {
      try {
        const h = await api.health().catch(() => null);
        if (h && !cancelled) setVersion(h.version);

        const parsed = parseHashRoute();
        if (parsed.loginCode) {
          window.history.replaceState(null, "", "#/boxes");
          const s = await api.loginWithCode(parsed.loginCode);
          if (!cancelled) {
            setSession(s);
            setAuthChecking(false);
          }
          return;
        }
        const s = await api.getSession();
        if (!cancelled) {
          setSession(s);
          setAuthChecking(false);
        }
      } catch {
        if (!cancelled) {
          setSession(null);
          setAuthChecking(false);
        }
      }
    };
    void init();
    return () => {
      cancelled = true;
    };
  }, []);

  const loadFleet = useCallback(async () => {
    if (!session?.authenticated) return;
    try {
      const [boxList, workerList, projectList, agentList] = await Promise.all([
        api.listBoxes(),
        api.listWorkers().catch(() => [] as Worker[]),
        api.listProjects().catch(() => [] as Project[]),
        api.listAgents().catch(() => [] as AgentInfo[]),
      ]);
      setBoxes(boxList.filter((b) => b.kind !== "version" && b.kind !== "template"));
      setWorkers(workerList);
      setProjects(projectList);
      setAgents(agentList);
    } catch {
      // Handled per-view if needed.
    }
  }, [session?.authenticated]);

  const runStreamingOp = useCallback(
    (
      title: string,
      subtitle: string,
      endpoint: string,
      body: Record<string, unknown>,
      opts?: { onDone?: (ev: OpStreamEvent) => void },
    ) => {
      const controller = new AbortController();
      setActiveOp({
        title,
        subtitle,
        running: true,
        logs: [],
        error: null,
        doneMessage: null,
        onCancel: () => controller.abort(),
      });
      void (async () => {
        try {
          const finalEv = await api.streamOperation(endpoint, body, {
            signal: controller.signal,
            onEvent: (ev) => {
              if (ev.type === "log" && ev.text) {
                const text = ev.text;
                setActiveOp((prev) =>
                  prev
                    ? {
                        ...prev,
                        logs: [...prev.logs, { stream: ev.stream === "stderr" ? "stderr" : "stdout", text }],
                      }
                    : prev,
                );
              } else if (ev.type === "error") {
                setActiveOp((prev) =>
                  prev
                    ? {
                        ...prev,
                        running: false,
                        error: ev.error || "Operation failed",
                      }
                    : prev,
                );
              } else if (ev.type === "done") {
                let doneMessage = "Completed.";
                if (ev.template) {
                  doneMessage = `Snapshotted template v${ev.template.version} (${ev.template.box})`;
                } else if (ev.checks) {
                  const fails = ev.checks.filter((c) => c.status === "fail").length;
                  doneMessage = fails > 0 ? `Doctor finished with ${fails} failure(s).` : "Template doctor checks passed.";
                } else if (ev.result) {
                  doneMessage = `Moved ${ev.result.kind} from ${ev.result.from} to ${ev.result.to}.`;
                } else if (ev.box) {
                  doneMessage = `Ready: ${ev.box.id}`;
                }
                setActiveOp((prev) =>
                  prev
                    ? {
                        ...prev,
                        running: false,
                        doneMessage,
                        checks: ev.checks,
                        resultBox: ev.box,
                      }
                    : prev,
                );
              }
            },
          });
          await loadFleet();
          setProjectRefreshSeq((n) => n + 1);
          if (finalEv?.type === "done") {
            opts?.onDone?.(finalEv);
          } else if (!finalEv) {
            setActiveOp((prev) => (prev && prev.running ? { ...prev, running: false, doneMessage: "Completed." } : prev));
          }
        } catch (e) {
          const aborted = controller.signal.aborted;
          setActiveOp((prev) =>
            prev
              ? {
                  ...prev,
                  running: false,
                  error: aborted ? "Stopped by user." : e instanceof Error ? e.message : String(e),
                }
              : prev,
          );
          await loadFleet();
          setProjectRefreshSeq((n) => n + 1);
        }
      })();
    },
    [loadFleet],
  );

  useEffect(() => {
    void loadFleet();
  }, [loadFleet]);

  // Live SSE event stream (cookie-authenticated).
  useEffect(() => {
    if (!session?.authenticated) return;
    return api.subscribeEvents((ev: SSEEvent) => {
      const now = new Date().toLocaleTimeString([], { hour12: false });
      if (!eventsPausedRef.current && ev.type !== "synced") {
        setEventLog((prev) =>
          [
            {
              ts: now,
              type: ev.type,
              subject: ev.box?.id || ev.worker?.name || ev.thread?.box || ev.id || "fleet",
              detail:
                ev.type === "box" && ev.box
                  ? `state=${ev.box.state}${ev.box.branch ? ` branch=${ev.box.branch}` : ""}`
                  : ev.type === "thread" && ev.thread
                    ? `#${ev.thread.n} ${ev.thread.title || ev.thread.agent || "thread"} (${ev.thread.state || "idle"})`
                    : ev.type === "worker" && ev.worker
                      ? `${ev.worker.name} online=${ev.worker.online}`
                      : ev.type,
            },
            ...prev,
          ].slice(0, 200),
        );
      }

      if (ev.type === "box" && ev.box) {
        const nb = ev.box;
        if (nb.kind === "version" || nb.kind === "template") return;
        setBoxes((prev) => {
          const idx = prev.findIndex((b) => b.id === nb.id);
          if (idx === -1) return [nb, ...prev];
          const copy = [...prev];
          // Replace, not merge: hutchd leaves zero values out, so a count that
          // fell to 0 (changes, unpushed) only clears by dropping the old one.
          // Threads come as their own events.
          copy[idx] = { ...nb, threads: nb.threads ?? copy[idx].threads };
          return copy;
        });
      } else if (ev.type === "box_removed" && ev.id) {
        setBoxes((prev) => prev.filter((b) => b.id !== ev.id));
      } else if (ev.type === "thread" && ev.thread) {
        const th = ev.thread;
        setBoxes((prev) =>
          prev.map((b) => {
            if (b.id !== th.box) return b;
            const list = [...(b.threads ?? [])];
            const idx = list.findIndex((t) => t.n === th.n);
            if (idx === -1) list.push(th);
            else list[idx] = th;
            return { ...b, threads: list };
          }),
        );
      } else if (ev.type === "thread_removed" && ev.id && ev.n !== undefined) {
        setBoxes((prev) =>
          prev.map((b) =>
            b.id === ev.id ? { ...b, threads: (b.threads ?? []).filter((t) => t.n !== ev.n) } : b,
          ),
        );
      } else if (ev.type === "worker" && ev.worker) {
        const nw = ev.worker;
        setWorkers((prev) => {
          const idx = prev.findIndex((w) => w.id === nw.id);
          if (idx === -1) return [...prev, nw];
          const copy = [...prev];
          copy[idx] = nw;
          return copy;
        });
      } else if (ev.type === "worker_removed" && ev.id) {
        setWorkers((prev) => prev.filter((w) => w.id !== ev.id));
      }
    }, setSseLive);
  }, [session?.authenticated]);

  const activeBox = useMemo(() => {
    if (route.page === "box" || route.page === "git" || route.page === "files") {
      return boxes.find((b) => b.id === route.id) ?? null;
    }
    return null;
  }, [boxes, route]);

  // Global keyboard shortcuts (ignored when typing or when overlays are open).
  useEffect(() => {
    let gPrefix = false;
    let gTimer: number | null = null;

    const onKeyDown = (e: KeyboardEvent) => {
      if (consoleState.open || promptOpen || showCreateBox || forkTarget || deleteTarget || showCreateKey || showAddMachine) return;
      const tag = (document.activeElement?.tagName ?? "").toLowerCase();
      if (tag === "input" || tag === "textarea" || tag === "select") return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;

      if (e.key === "?") {
        e.preventDefault();
        setShowShortcuts((v) => !v);
        return;
      }
      if (e.key === "Escape") {
        setShowShortcuts(false);
        setMobileNavOpen(false);
        return;
      }
      if (gPrefix) {
        gPrefix = false;
        if (gTimer) window.clearTimeout(gTimer);
        const map: Partial<Record<string, Route>> = {
          b: { page: "boxes" },
          s: { page: "snapshots" },
          m: { page: "machines" },
          p: { page: "projects" },
          k: { page: "keys" },
          a: { page: "agents" },
          l: { page: "user-layer" },
          e: { page: "events" },
          c: { page: "config" },
        };
        const target = map[e.key];
        if (target) {
          e.preventDefault();
          navigate(target);
        }
        return;
      }
      if (e.key === "g") {
        gPrefix = true;
        gTimer = window.setTimeout(() => {
          gPrefix = false;
        }, 900);
        return;
      }
      if (activeBox && route.page === "box") {
        if (e.key === "c" || e.key === "`") {
          e.preventDefault();
          setConsoleState({ open: true });
        } else if (e.key === "p") {
          e.preventDefault();
          setPromptOpen(true);
        } else if (e.key === "d") {
          e.preventDefault();
          navigate({ page: "git", id: activeBox.id });
        } else if (e.key === "f") {
          e.preventDefault();
          setForkTarget(activeBox);
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [activeBox, route.page, consoleState.open, promptOpen, showCreateBox, forkTarget, deleteTarget, showCreateKey, showAddMachine, navigate]);

  const handleTokenLogin = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!tokenInput.trim()) return;
    setAuthError(null);
    try {
      const s = await api.loginWithToken(tokenInput.trim());
      setSession(s);
      setTokenInput("");
    } catch (err) {
      setAuthError(err instanceof Error ? err.message : "Sign-in failed");
    }
  };

  const handleSignOut = async () => {
    try {
      await api.logout();
    } catch {
      // Ignore error.
    }
    setSession(null);
    setBoxes([]);
    setWorkers([]);
  };

  const handleWake = async (box: Box) => {
    const updated = await api.wakeBox(box.id);
    setBoxes((prev) =>
      prev.some((b) => b.id === updated.id)
        ? prev.map((b) => (b.id === updated.id ? { ...b, ...updated } : b))
        : [...prev, updated],
    );
    setConsoleState((prev) =>
      prev.box?.id === updated.id ? { ...prev, box: { ...prev.box, ...updated } } : prev,
    );
    notify(`Woke ${box.id}`);
  };

  const handleSleep = async (box: Box) => {
    const updated = await api.sleepBox(box.id);
    setBoxes((prev) => prev.map((b) => (b.id === updated.id ? { ...b, ...updated } : b)));
    notify(`Put ${box.id} to sleep`);
  };

  const handleSnapshot = async (box: Box) => {
    const snap = await api.snapshotBox(box.id);
    notify(`Saved snapshot ${snap.id}`);
    void loadFleet();
  };

  const handleNewThread = async (
    box: Box,
    agent?: string,
    size?: { rows: number; cols: number },
    dir?: string,
  ): Promise<Thread | null> => {
    try {
      const th = await api.createThread(box.id, {
        ...(agent ? { agent } : { cmd: "bash" }),
        ...(size ? { rows: size.rows, cols: size.cols } : {}),
        ...(dir ? { dir } : {}),
      });
      setBoxes((prev) =>
        prev.some((b) => b.id === box.id)
          ? prev.map((b) =>
              b.id === box.id
                ? { ...b, threads: [...(b.threads ?? []).filter((t) => t.n !== th.n), th] }
                : b,
            )
          : [...prev, { ...box, threads: [th] }],
      );
      return th;
    } catch (err) {
      notify(err instanceof Error ? err.message : "Failed to start thread");
      return null;
    }
  };

  const openBoxWithShell = async (box: Box) => {
    const live = boxes.find((b) => b.id === box.id) ?? box;
    if (live.state !== "running") {
      setConsoleState({ open: true, box: live });
      return;
    }
    const existing = (live.threads ?? []).at(0);
    if (existing) {
      setConsoleState({ open: true, box: live, thread: existing.n });
      return;
    }
    const th = await handleNewThread(live);
    setConsoleState({ open: true, box: th ? { ...live, threads: [th] } : live, thread: th?.n });
  };

  // Sign-in Gate (pure black / pure white)
  if (authChecking) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-bg text-[13px] text-ink-3">
        Checking session...
      </div>
    );
  }

  if (!session?.authenticated) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-bg p-4 text-ink">
        <div className="w-full max-w-[400px] rounded-[2px] border border-line-2 bg-surface p-6">
          <div className="mb-6 flex items-center text-ink">
            <HutchWordmark className="h-10 w-auto" />
          </div>
          <p className="mb-4 text-[13px] text-ink-2">
            Run <code className="font-mono text-ink">hutch web</code> for a one-time login link, or paste an API key below to start an HttpOnly browser session.
          </p>
          {authError && (
            <div className="mb-4 rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12.5px] text-err">
              {authError}
            </div>
          )}
          <form onSubmit={(e) => void handleTokenLogin(e)} className="space-y-3">
            <div>
              <label htmlFor="hutch-token" className="mb-1.5 block text-[12px] font-medium text-ink-2">
                API key
              </label>
              <input
                id="hutch-token"
                type="password"
                autoFocus
                value={tokenInput}
                onChange={(e) => setTokenInput(e.target.value)}
                placeholder="ht_..."
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[14px] text-ink placeholder-ink-3"
              />
            </div>
            <button
              type="submit"
              className="h-11 w-full rounded-[2px] bg-cta text-[14px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Sign in
            </button>
          </form>
        </div>
      </div>
    );
  }

  const runningCount = boxes.filter((b) => b.state === "running").length;
  const leadWorker = workers.find((w) => w.lead) ?? workers.at(0);
  // hutchd names a box's machine only when there are several; pages that show
  // it anyway look the name up rather than show the worker's ID.
  const withMachine = (b: Box): Box => (b.machine ? b : { ...b, machine: workers.find((w) => w.id === b.worker)?.name });
  const filteredBoxes = boxes.filter((b) => {
    if (!boxFilter.trim()) return true;
    const q = boxFilter.toLowerCase();
    return (
      b.id.toLowerCase().includes(q) ||
      (b.branch ?? "").toLowerCase().includes(q) ||
      (b.machine ?? "").toLowerCase().includes(q) ||
      (b.project ?? "").toLowerCase().includes(q)
    );
  });

  const sidebarContent = (
    <div className="flex min-h-full flex-col">
      <button
        type="button"
        onClick={() => navigate({ page: "boxes" })}
        className="mb-6 block w-full text-left text-ink"
      >
        <HutchWordmark className="h-auto w-full" />
      </button>

      {/* Fleet chip */}
      <div className="mb-4 rounded-[2px] border border-line-2 bg-surface px-3.5 py-2.5">
        <div className="font-mono text-[14.5px] font-medium text-ink">{leadWorker?.name || "homelab"}</div>
        <div className="mt-0.5 font-mono text-[12px] text-ink-3">
          lead · {workers.length} {workers.length === 1 ? "machine" : "machines"}
        </div>
      </div>

      {/* Navigation */}
      <nav className="flex flex-1 flex-col gap-1 border-t border-line pt-4">
        <NavItem
          active={route.page === "boxes" || route.page === "box" || route.page === "git" || route.page === "files"}
          onClick={() => navigate({ page: "boxes" })}
          icon={<PixelBox className="h-5 w-5" />}
          label="Boxes"
          right={`${runningCount}/${boxes.length}`}
        />
        <NavItem
          active={route.page === "snapshots"}
          onClick={() => navigate({ page: "snapshots" })}
          icon={<Camera className="h-5 w-5" />}
          label="Snapshots"
        />
        <NavItem
          active={route.page === "machines"}
          onClick={() => navigate({ page: "machines" })}
          icon={<Server className="h-5 w-5" />}
          label="Machines"
          right={workers.length > 0 ? String(workers.length) : undefined}
        />
        <NavItem
          active={route.page === "projects" || route.page === "project"}
          onClick={() => navigate({ page: "projects" })}
          icon={<FolderGit2 className="h-5 w-5" />}
          label="Projects"
          right={projects.length > 0 ? String(projects.length) : undefined}
        />
        <NavItem
          active={route.page === "keys"}
          onClick={() => navigate({ page: "keys" })}
          icon={<KeyRound className="h-5 w-5" />}
          label="API keys"
        />
        <NavItem
          active={route.page === "agents"}
          onClick={() => navigate({ page: "agents" })}
          icon={<Sparkles className="h-5 w-5" />}
          label="Agents & Proxying"
        />
        <NavItem
          active={route.page === "user-layer"}
          onClick={() => navigate({ page: "user-layer" })}
          icon={<Plug className="h-5 w-5" />}
          label="Agent config"
        />
        <NavItem
          active={route.page === "events"}
          onClick={() => navigate({ page: "events" })}
          icon={<Activity className="h-5 w-5" />}
          label="Events"
          liveDot={sseLive}
        />
        <NavItem
          active={route.page === "config"}
          onClick={() => navigate({ page: "config" })}
          icon={<SlidersHorizontal className="h-5 w-5" />}
          label="Config"
        />
      </nav>

      {/* Pinned bottom Light | Dark switch + full-width red Sign out + version */}
      <div className="mt-6 space-y-2 pt-3">
        <div className="grid grid-cols-2 overflow-hidden rounded-[2px] border border-line-2">
          <button
            type="button"
            onClick={() => setTheme("light")}
            className={`flex h-11 items-center justify-center gap-2 border-r border-line text-[14px] ${
              theme === "light" ? "bg-accent-bg font-medium text-ink" : "text-ink-2 hover:text-ink"
            }`}
          >
            <Sun className="h-4.5 w-4.5" />
            Light
          </button>
          <button
            type="button"
            onClick={() => setTheme("dark")}
            className={`flex h-11 items-center justify-center gap-2 text-[14px] ${
              theme === "dark" ? "bg-accent-bg font-medium text-ink" : "text-ink-2 hover:text-ink"
            }`}
          >
            <Moon className="h-4.5 w-4.5" />
            Dark
          </button>
        </div>

        <button
          type="button"
          onClick={() => void handleSignOut()}
          className="flex h-11 w-full items-center justify-center gap-2 rounded-[2px] border border-err-line bg-err-bg text-[14px] font-medium text-err transition hover:bg-err hover:text-white"
        >
          <LogOut className="h-4.5 w-4.5" />
          Sign out
        </button>

        <div className="flex items-center justify-between px-1 pt-1 font-mono text-[11.5px] text-ink-3">
          <span>{version ? `hutchd ${version.split("-")[0]}` : "hutchd"}</span>
          <button type="button" onClick={() => setShowShortcuts(true)} className="hover:text-ink">
            ? shortcuts
          </button>
        </div>
      </div>
    </div>
  );

  return (
    <div className="grid min-h-dvh grid-cols-1 bg-bg text-ink md:grid-cols-[264px_minmax(0,1fr)]">
      {/* Desktop full-height sticky sidebar */}
      <aside className="sticky top-0 hidden h-dvh overflow-y-auto border-r border-line bg-side px-4 py-6 md:block">
        {sidebarContent}
      </aside>

      {/* Mobile off-canvas sidebar */}
      {mobileNavOpen && (
        <div
          className="fixed inset-0 z-40 flex bg-[var(--scrim)] md:hidden"
          onClick={(e) => {
            if (e.target === e.currentTarget) setMobileNavOpen(false);
          }}
        >
          <aside className="h-full w-[264px] overflow-y-auto border-r border-line bg-side px-3.5 py-5">
            {sidebarContent}
          </aside>
        </div>
      )}

      <div className="flex min-w-0 flex-col">
        {/* Mobile top bar */}
        <header className="sticky top-0 z-30 flex h-13 items-center justify-between border-b border-line bg-bg px-4 md:hidden">
          <div className="flex items-center gap-3">
            <button
              type="button"
              aria-label="Menu"
              onClick={() => setMobileNavOpen((v) => !v)}
              className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] border border-line-2 text-ink"
            >
              {mobileNavOpen ? <X className="h-4 w-4" /> : <Menu className="h-4 w-4" />}
            </button>
            <HutchWordmark className="h-5.5 w-auto text-ink" />
          </div>
          <button
            type="button"
            onClick={() => {
              setCreateBoxProject(null);
              setShowCreateBox(true);
            }}
            className="inline-flex h-11 items-center gap-1 rounded-[2px] bg-cta px-4 text-[14px] font-medium text-cta-ink"
          >
            <Plus className="h-3.5 w-3.5" />
            New box
          </button>
        </header>

        <main className="flex-1 px-5 py-6 sm:px-8 sm:py-8 lg:px-10 lg:py-8">
          {/* Boxes list */}
          {route.page === "boxes" && (
            <div className="w-full">
              <div className="mb-5 flex flex-wrap items-center justify-between gap-4">
                <h1 className="text-[28px] font-medium tracking-[-0.02em] text-ink">Boxes</h1>
                <button
                  type="button"
                  onClick={() => {
                    setCreateBoxProject(null);
                    setShowCreateBox(true);
                  }}
                  className="hidden h-11 items-center gap-2 rounded-[2px] bg-cta px-5 text-[15px] font-medium text-cta-ink hover:bg-cta-hover md:inline-flex"
                >
                  <Plus className="h-5 w-5" />
                  New
                </button>
              </div>

              <div className="mb-5 flex flex-wrap items-center gap-2.5">
                <div className="relative w-full sm:w-80">
                  <Search className="pointer-events-none absolute top-1/2 left-3.5 h-4.5 w-4.5 -translate-y-1/2 text-ink-3" />
                  <input
                    type="text"
                    value={boxFilter}
                    onChange={(e) => setBoxFilter(e.target.value)}
                    placeholder="Search name, branch, machine..."
                    className="h-11 w-full rounded-[2px] border border-line-2 bg-bg pr-3.5 pl-10 text-[14.5px] text-ink placeholder-ink-3"
                  />
                </div>

              </div>

              <BoxList boxes={filteredBoxes} onOpen={(id) => navigate({ page: "box", id })} />
            </div>
          )}

          {/* Box detail */}
          {route.page === "box" &&
            (activeBox ? (
              <BoxDetailPage
                box={withMachine(activeBox)}
                previewListen={session.preview_listen}
                availableAgents={agents.filter((a) => a.authenticated).map((a) => a.name)}
                onBack={() => navigate({ page: "boxes" })}
                onOpenConsole={(opts) => setConsoleState({ open: true, ...opts })}
                onOpenPrompt={() => setPromptOpen(true)}
                onOpenGit={() => navigate({ page: "git", id: activeBox.id })}
                onOpenFork={() => setForkTarget(activeBox)}
                onOpenDelete={() => setDeleteTarget(activeBox)}
                onOpenCreateKey={() => {
                  setCreateKeyBox(activeBox.id);
                  setShowCreateKey(true);
                }}
                onOpenFiles={() => navigate({ page: "files", id: activeBox.id })}
                onOpenExec={() => setExecBox(activeBox)}
                onOpenResize={() => setResizeBox(activeBox)}
                onOpenMove={() => setMoveBox(activeBox)}
                onWake={() => handleWake(activeBox)}
                onSleep={() => handleSleep(activeBox)}
                onSnapshot={() => handleSnapshot(activeBox)}
                onNewThread={(agent) => handleNewThread(activeBox, agent)}
                onNotify={notify}
                onRefresh={() => void loadFleet()}
                keyRefreshSeq={keyRefreshSeq}
              />
            ) : (
              <div className="mx-auto max-w-[1040px]">
                <button
                  type="button"
                  onClick={() => navigate({ page: "boxes" })}
                  className="mb-4 text-[13px] text-ink-2 hover:text-ink"
                >
                  ‹ Boxes
                </button>
                <div className="rounded-[2px] border border-line bg-surface p-8 text-center text-[13px] text-ink-3">
                  Box <span className="font-mono text-ink">{route.id}</span> not found.
                </div>
              </div>
            ))}

          {/* Git sub-page */}
          {route.page === "git" && activeBox && (
            <GitView
              key={`${activeBox.id}:${route.wt ?? ""}`}
              box={activeBox}
              wt={route.wt}
              onWorktree={(wt) => navigate({ page: "git", id: activeBox.id, wt })}
              agents={agents.filter((a) => a.authenticated).map((a) => a.name)}
              onStartThread={async (agent, dir) => {
                const th = await handleNewThread(activeBox, agent, undefined, dir);
                if (th) setConsoleState({ open: true, box: { ...activeBox, threads: [...(activeBox.threads ?? []), th] }, thread: th.n });
              }}
              onBack={() => navigate({ page: "box", id: activeBox.id })}
              onWake={() => handleWake(activeBox)}
              onNotify={notify}
            />
          )}

          {route.page === "files" && activeBox && (
            <FileBrowser
              key={activeBox.id}
              box={activeBox}
              onBack={() => navigate({ page: "box", id: activeBox.id })}
              onWake={() => handleWake(activeBox)}
              onNotify={notify}
            />
          )}

          {route.page === "snapshots" && (
            <SnapshotsPage
              onFork={(snap) => {
                const match = boxes.find((b) => b.id === snap.box);
                if (match) {
                  setForkTarget(match);
                } else {
                  setRestoreTarget(snap);
                }
              }}
              onRestore={(snap) => setRestoreTarget(snap)}
            />
          )}

          {route.page === "machines" && (
            <MachinesPage
              workers={workers}
              boxes={boxes}
              onAddMachine={() => setShowAddMachine(true)}
              onReload={() => void loadFleet()}
              onNotify={notify}
            />
          )}

          {route.page === "projects" && (
            <ProjectsPage
              projects={projects}
              boxes={boxes}
              onAddProject={() => setShowAddProject(true)}
              onOpenProject={(pid) => navigate({ page: "project", id: pid })}
              onNewBoxForProject={(pid) => {
                setCreateBoxProject(pid);
                setShowCreateBox(true);
              }}
            />
          )}

          {route.page === "project" && (
            <ProjectDetailPage
              projectId={route.id}
              refreshSeq={projectRefreshSeq}
              onBack={() => navigate({ page: "projects" })}
              onOpenBox={(boxId) => navigate({ page: "box", id: boxId })}
              onOpenBoxConsole={(box) => void openBoxWithShell(box)}
              onNewBoxForProject={(pid) => {
                setCreateBoxProject(pid);
                setShowCreateBox(true);
              }}
              onRunOperation={(title, subtitle, endpoint, body, opts) => {
                runStreamingOp(title, subtitle, endpoint, body, opts);
              }}
              onDeleted={() => {
                void loadFleet();
                navigate({ page: "projects" });
              }}
              onNotify={notify}
            />
          )}

          {route.page === "keys" && (
            <APIKeysPage
              key={keyRefreshSeq}
              currentTokenId={session.token?.id}
              onCreateKey={() => {
                setCreateKeyBox(undefined);
                setShowCreateKey(true);
              }}
              onNotify={notify}
            />
          )}

          {route.page === "agents" && <AgentsPage onNotify={notify} />}
          {route.page === "user-layer" && <UserLayerPage onNotify={notify} />}

          {route.page === "events" && (
            <EventsPage
              events={eventLog}
              live={sseLive}
              paused={eventsPaused}
              onTogglePause={() => setEventsPaused((p) => !p)}
            />
          )}

          {route.page === "config" && <ConfigPage onNotify={notify} />}
        </main>
      </div>

      {/* Drawers & Modals */}
      {(() => {
        const stateBox = consoleState.box;
        const consoleBox = stateBox
          ? (boxes.find((b) => b.id === stateBox.id) ?? stateBox)
          : activeBox;
        if (!consoleState.open || !consoleBox) return null;
        return (
          <ConsoleDrawer
            box={consoleBox}
            theme={theme}
            availableAgents={agents.filter((a) => a.authenticated).map((a) => a.name)}
            initialThread={consoleState.thread}
            canSerial={session.token?.scopes.includes("admin") ?? false}
            onClose={() => setConsoleState({ open: false })}
            onWake={() => handleWake(consoleBox)}
            onNewThread={(agent, size) => handleNewThread(consoleBox, agent, size)}
            onDeleteThread={async (n) => {
              setBoxes((prev) =>
                prev.map((b) =>
                  b.id === consoleBox.id ? { ...b, threads: (b.threads ?? []).filter((t) => t.n !== n) } : b,
                ),
              );
              setConsoleState((prev) =>
                prev.box?.id === consoleBox.id
                  ? { ...prev, box: { ...prev.box, threads: (prev.box.threads ?? []).filter((t) => t.n !== n) } }
                  : prev,
              );
              try {
                await api.deleteThread(consoleBox.id, n);
              } catch (e) {
                notify(e instanceof Error ? e.message : String(e));
                void loadFleet();
              }
            }}
          />
        );
      })()}

      {activeOp && (
        <OperationLogDrawer
          op={activeOp}
          onClose={() => {
            if (activeOp.running && activeOp.onCancel) activeOp.onCancel();
            setActiveOp(null);
          }}
          onOpenBoxConsole={(b) => {
            setActiveOp(null);
            void openBoxWithShell(b);
          }}
        />
      )}

      {showAddProject && (
        <AddProjectModal
          onClose={() => setShowAddProject(false)}
          onStartCreate={async (req) => {
            if (req.mode === "register") {
              const res = await api.createProject(req);
              setShowAddProject(false);
              await loadFleet();
              notify(`Registered ${res.project.id}`);
              navigate({ page: "project", id: res.project.id });
              return;
            }
            setShowAddProject(false);
            runStreamingOp(
              req.mode === "build_snapshot" ? "Add project · build & snapshot" : "Add project · boot template box",
              req.repo,
              "/v1/projects",
              req,
              {
                onDone: (ev) => {
                  if (ev.project?.id) {
                    navigate({ page: "project", id: ev.project.id });
                  }
                },
              },
            );
          }}
        />
      )}

      {promptOpen && activeBox && (
        <PromptDrawer
          box={activeBox}
          onClose={() => setPromptOpen(false)}
          onBoxUpdated={() => void loadFleet()}
        />
      )}

      {showCreateBox && (
        <CreateBoxModal
          projects={projects}
          boxes={boxes}
          agents={agents.filter((a) => a.authenticated).map((a) => a.name)}
          initialProject={createBoxProject ?? undefined}
          onClose={() => setShowCreateBox(false)}
          onCreated={(box) => {
            setBoxes((prev) => [box, ...prev.filter((b) => b.id !== box.id)]);
            navigate({ page: "box", id: box.id });
            if (box.thread_error) {
              notify(`Created ${box.id}, but its terminal failed: ${box.thread_error}`);
            } else if (box.thread) {
              notify(`Created ${box.id} with ${box.thread.agent || "a command"} in #${box.thread.n}`);
              setConsoleState({ open: true, box, thread: box.thread.n });
            } else {
              notify(`Created ${box.id}`);
            }
          }}
        />
      )}

      {forkTarget && (
        <ForkModal
          box={forkTarget}
          workers={workers}
          onClose={() => setForkTarget(null)}
          onForked={(forked) => {
            setBoxes((prev) => [forked, ...prev.filter((b) => b.id !== forked.id)]);
            navigate({ page: "box", id: forked.id });
            notify(`Forked ${forkTarget.id} → ${forked.id}`);
          }}
        />
      )}

      {restoreTarget && (
        <RestoreSnapshotModal
          snapshot={restoreTarget}
          onClose={() => setRestoreTarget(null)}
          onRestored={(box) => {
            setBoxes((prev) => [box, ...prev.filter((b) => b.id !== box.id)]);
            navigate({ page: "box", id: box.id });
            notify(`Restored ${restoreTarget.id} → ${box.id}`);
          }}
        />
      )}

      {deleteTarget && (
        <DeleteBoxModal
          box={deleteTarget}
          onClose={() => setDeleteTarget(null)}
          onDeleted={() => {
            const id = deleteTarget.id;
            setBoxes((prev) => prev.filter((b) => b.id !== id));
            navigate({ page: "boxes" });
            notify(`Deleted ${id}`);
          }}
        />
      )}

      {showCreateKey && (
        <CreateKeyModal
          lockedBox={createKeyBox}
          onClose={() => setShowCreateKey(false)}
          onCreated={() => setKeyRefreshSeq((n) => n + 1)}
        />
      )}

      {showAddMachine && (
        <AddMachineModal workers={workers} onClose={() => setShowAddMachine(false)} />
      )}

      {execBox && <ExecDrawer box={boxes.find((b) => b.id === execBox.id) ?? execBox} onClose={() => setExecBox(null)} />}
      {resizeBox && (
        <ResizeModal
          box={resizeBox}
          onClose={() => setResizeBox(null)}
          onSubmit={(body) =>
            runStreamingOp(`Resize ${resizeBox.id}`, `POST /v1/boxes/${resizeBox.id}/resize`, `/v1/boxes/${encodeURIComponent(resizeBox.id)}/resize`, body)
          }
        />
      )}
      {moveBox && (
        <MoveModal
          box={withMachine(moveBox)}
          workers={workers}
          onClose={() => setMoveBox(null)}
          onSubmit={(body) =>
            runStreamingOp(`Move ${moveBox.id}`, body.to ? `to ${body.to}` : "to any machine with room", `/v1/boxes/${encodeURIComponent(moveBox.id)}/move`, body)
          }
        />
      )}

      {showShortcuts && <ShortcutsModal onClose={() => setShowShortcuts(false)} />}

      {/* Toast */}
      {toast && (
        <div className="fixed right-5 bottom-5 z-50 rounded-[2px] border border-accent-line bg-accent-bg px-3.5 py-2 text-[12.5px] text-ink">
          {toast}
        </div>
      )}
    </div>
  );
}

function NavItem({
  active,
  onClick,
  icon,
  label,
  right,
  liveDot,
}: {
  active: boolean;
  onClick: () => void;
  icon: React.ReactNode;
  label: string;
  right?: string;
  liveDot?: boolean;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`flex h-11 w-full items-center gap-3 rounded-[2px] border px-3.5 text-left text-[15px] transition ${
        active
          ? "border-accent-line bg-accent-bg font-medium text-ink"
          : "border-transparent text-ink-2 hover:bg-surface-2 hover:text-ink"
      }`}
    >
      <span className={active ? "text-ink" : "text-ink-2"}>{icon}</span>
      <span className="truncate">{label}</span>
      {right && <span className="ml-auto font-mono text-[12px] text-ink-3">{right}</span>}
      {liveDot !== undefined && (
        <span className={`ml-auto h-2 w-2 rounded-full ${liveDot ? "bg-ok-dot" : "bg-ink-3"}`} />
      )}
    </button>
  );
}
