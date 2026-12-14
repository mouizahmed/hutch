import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { Button, Popover, PreviewTrigger } from "react-aria-components";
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
  PixelSignal as Activity,
  PixelSliders as SlidersHorizontal,
  PixelSparkles as Sparkles,
  PixelSun as Sun,
} from "./components/PixelIcons";
import {
  api,
  APIError,
  type AgentInfo,
  type Box,
  type OperationInfo,
  type OpStreamEvent,
  type Project,
  type SessionInfo,
  type Snapshot,
  type SSEEvent,
  type Thread,
  type Worker,
  errText,
} from "./lib/api";
import { applyTheme, loadTheme, type Theme } from "./lib/theme";
import { tailscaleName } from "./lib/tailnet";
import { applyBoxEvent, applyWorkerEvent, describeEvent, liveWorkers } from "./lib/fleet";
import { UserLayerPage } from "./components/UserLayerPage";
import { BoxDetailPage } from "./components/BoxDetailPage";
import { BoxList } from "./components/BoxList";
import { ConsoleDrawer } from "./components/ConsoleDrawer";
import { FleetMenu } from "./components/FleetMenu";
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
import { parseLocation, routeToPath, type Route } from "./lib/routes";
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

type Overlay =
  | { kind: "createBox"; project?: string | undefined }
  | { kind: "addProject" }
  | { kind: "fork"; box: Box }
  | { kind: "restore"; snapshot: Snapshot }
  | { kind: "delete"; box: Box }
  | { kind: "createKey"; box?: string | undefined }
  | { kind: "addMachine" }
  | { kind: "shortcuts" }
  | { kind: "exec"; box: Box }
  | { kind: "resize"; box: Box }
  | { kind: "move"; box: Box };

function currentLocation() {
  return parseLocation(window.location);
}

function HutchWordmark({ className = "h-7 w-auto" }: { className?: string | undefined }) {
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

/** What the dialog says when an operation is done. */
function doneMessage(ev: OpStreamEvent): string {
  if (ev.template) return `Snapshotted template v${ev.template.version} (${ev.template.box})`;
  if (ev.checks) {
    const fails = ev.checks.filter((c) => c.status === "fail").length;
    return fails > 0 ? `Doctor finished with ${fails} failure(s).` : "Template doctor checks passed.";
  }
  if (ev.result) return `Moved ${ev.result.kind} from ${ev.result.from} to ${ev.result.to}.`;
  if (ev.upgrade) {
    const up = ev.upgrade.upgraded.length;
    const skipped = ev.upgrade.skipped ?? [];
    const parts = [`Upgraded ${up} machine${up === 1 ? "" : "s"} to ${ev.upgrade.version}`];
    if (skipped.length > 0) {
      parts.push(`skipped ${skipped.map((s) => s.name).join(", ")}`);
    }
    return parts.join("; ") + (ev.upgrade.lead_restarting ? " (lead restarting)." : ".");
  }
  if (ev.box) return `Ready: ${ev.box.id}`;
  return "Completed.";
}

export function App() {
  const [theme, setTheme] = useState<Theme>(() => loadTheme());
  const [session, setSession] = useState<SessionInfo | null>(null);
  const [authChecking, setAuthChecking] = useState(true);
  const [tokenInput, setTokenInput] = useState("");
  const [authError, setAuthError] = useState<string | null>(null);

  const [route, setRoute] = useState<Route>(() => currentLocation().route);
  const [version, setVersion] = useState("");
  const [boxes, setBoxes] = useState<Box[]>([]);
  const [workers, setWorkers] = useState<Worker[]>([]);
  // The fleet list has come back once, so an empty one means no machines.
  const [workersLoaded, setWorkersLoaded] = useState(false);
  const [projects, setProjects] = useState<Project[]>([]);
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [sseLive, setSseLive] = useState(false);
  const [eventsPaused, setEventsPaused] = useState(false);
  const [eventLog, setEventLog] = useState<EventRow[]>([]);
  // Bumped when the console reaches a new lead: the event stream starts over there.
  const [eventsSeq, setEventsSeq] = useState(0);

  const [boxFilter, setBoxFilter] = useState("");
  const [mobileNavOpen, setMobileNavOpen] = useState(false);

  // Overlays
  const [consoleState, setConsoleState] = useState<{ open: boolean; box?: Box | undefined; thread?: number | undefined }>({ open: false });
  const [promptOpen, setPromptOpen] = useState(false);
  const [activeOp, setActiveOp] = useState<ActiveOperation | null>(null);
  // The one dialog or drawer open over the page, if any.
  const [overlay, setOverlay] = useState<Overlay | null>(null);
  const close = () => setOverlay(null);
  const [projectRefreshSeq, setProjectRefreshSeq] = useState(0);
  const [keyRefreshSeq, setKeyRefreshSeq] = useState(0);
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
    const targetPath = routeToPath(next);
    if (window.location.pathname + window.location.search !== targetPath || window.location.hash) {
      window.history.pushState(null, "", targetPath);
    }
  }, []);

  useEffect(() => {
    applyTheme(theme);
  }, [theme]);

  useEffect(() => {
    const sync = () => {
      const parsed = currentLocation();
      if (parsed.loginCode) return;
      if (parsed.fromHash) {
        window.history.replaceState(null, "", routeToPath(parsed.route));
      }
      setRoute(parsed.route);
    };
    window.addEventListener("popstate", sync);
    window.addEventListener("hashchange", sync);
    return () => {
      window.removeEventListener("popstate", sync);
      window.removeEventListener("hashchange", sync);
    };
  }, []);

  // Bootstrap session: exchange one-time `hutch web` code if present, else check existing HttpOnly cookie.
  useEffect(() => {
    let cancelled = false;
    const init = async () => {
      try {
        const h = await api.health().catch(() => null);
        if (h && !cancelled) setVersion(h.version);

        const parsed = currentLocation();
        if (parsed.loginCode) {
          window.history.replaceState(null, "", "/boxes");
          const s = await api.loginWithCode(parsed.loginCode);
          if (!cancelled) {
            setSession(s);
            setAuthChecking(false);
          }
          return;
        }
        if (parsed.fromHash) {
          window.history.replaceState(null, "", routeToPath(parsed.route));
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
      setWorkers(liveWorkers(workerList));
      setWorkersLoaded(true);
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
      opts?: { onDone?: ((ev: OpStreamEvent) => void) | undefined},
    ) => {
      function run() {
        const controller = new AbortController();
        const { signal } = controller;
        const stopped = () => signal.aborted;
        let opId = "";
        let settled = false as boolean;
        let following = false; // reattached: the stream replays the kept output from its start
        const update = (patch: Partial<ActiveOperation>) => setActiveOp((prev) => (prev ? { ...prev, ...patch } : prev));
        const addLog = (stream: "stdout" | "stderr", text: string) =>
          setActiveOp((prev) => (prev ? { ...prev, logs: [...prev.logs, { stream, text }] } : prev));

        // Cancel stops the operation on hutchd; closing the dialog only stops following.
        const cancel = async () => {
          update({ onCancel: undefined });
          try {
            await api.cancelOperation(opId);
          } catch (e) {
            if (!(e instanceof APIError && e.status === 409)) addLog("stderr", `Cancel failed: ${errText(e)}\n`);
          }
          const info = await api.getOperation(opId).catch(() => null);
          if (settled) return;
          if (info && info.state !== "running") {
            controller.abort();
            await settle(info.state === "done" ? { type: "done", ...info.result } : { type: "error", error: info.error || info.state }, info);
          } else {
            update({ onCancel: () => void cancel() });
          }
        };

        const onEvent = (ev: OpStreamEvent) => {
          if (ev.type === "operation" && ev.id) {
            opId = ev.id;
            setActiveOp((prev) =>
              prev
                ? { ...prev, opId, reconnecting: false, logs: following ? [] : prev.logs, onCancel: () => void cancel() }
                : prev,
            );
          } else if (ev.type === "log" && ev.text) {
            addLog(ev.stream === "stderr" ? "stderr" : "stdout", ev.text);
          }
        };

        // The stream ended without a result: follow the operation again until it has one.
        const reattach = async (): Promise<OpStreamEvent | null> => {
          const giveUp = 10 * 60_000;
          let deadline = Date.now() + giveUp;
          update({ reconnecting: true });
          for (let attempt = 0; ; ) {
            await new Promise<void>((resolve) => {
              const t = setTimeout(resolve, Math.min(10_000, 1000 * 2 ** attempt));
              signal.addEventListener("abort", () => { clearTimeout(t); resolve(); }, { once: true });
            });
            if (signal.aborted) return null;
            let connected = false as boolean;
            try {
              following = true;
              const ev = await api.followOperation(opId, {
                signal,
                onEvent: (e) => {
                  connected = true;
                  onEvent(e);
                },
              });
              if (ev) return ev;
            } catch (e) {
              if (stopped()) return null;
              // The operation is unknown or the token is refused: retrying won't help.
              if (e instanceof APIError && e.status < 500 && e.status !== 408 && e.status !== 429) {
                return { type: "error", error: e.message };
              }
            }
            update({ reconnecting: true });
            if (connected) {
              attempt = 0;
              deadline = Date.now() + giveUp;
            } else {
              attempt++;
            }
            if (Date.now() > deadline) {
              return {
                type: "error",
                error: "Could not reach hutchd for 10 minutes. The operation may still be running on the machine; check its box before trying again.",
              };
            }
          }
        };

        const settle = async (ev: OpStreamEvent, known?: OperationInfo) => {
          if (settled) return;
          settled = true;
          if (ev.type === "done") {
            update({
              running: false,
              reconnecting: false,
              onCancel: undefined,
              doneMessage: doneMessage(ev),
              checks: ev.checks,
              resultBox: ev.box,
            });
          } else {
            const info = known ?? (opId ? await api.getOperation(opId).catch(() => null) : null);
            if (info?.state === "interrupted") {
              const box = info.box ? await api.getBox(info.box).catch(() => null) : null;
              update({
                running: false,
                reconnecting: false,
                onCancel: undefined,
                error: "hutchd restarted before this finished.",
                boxNote: box ? `${box.id} is ${box.state}${box.machine ? ` on ${box.machine}` : ""}.` : null,
                onRetry: run,
              });
            } else {
              update({ running: false, reconnecting: false, onCancel: undefined, error: ev.error || info?.error || "Operation failed" });
            }
          }
          await loadFleet();
          setProjectRefreshSeq((n) => n + 1);
          if (ev.type === "done") opts?.onDone?.(ev);
        };

        setActiveOp({
          title,
          subtitle,
          running: true,
          logs: [],
          error: null,
          doneMessage: null,
          onDetach: () => controller.abort(),
        });
        void (async () => {
          try {
            let ev: OpStreamEvent | null = null;
            try {
              ev = await api.streamOperation(endpoint, body, { signal, onEvent });
            } catch (e) {
              // A refusal (hutchd restarting, bad request) is the answer; a dropped connection is not.
              if (signal.aborted || e instanceof APIError) throw e;
            }
            if (!ev && !signal.aborted) {
              if (!opId) throw new Error("Connection to hutchd lost before the operation started. Check the box before trying again.");
              ev = await reattach();
            }
            if (ev) await settle(ev);
          } catch (e) {
            if (!signal.aborted && !settled) {
              settled = true;
              update({
                running: false,
                reconnecting: false,
                onCancel: undefined,
                error: errText(e),
                onRetry: e instanceof APIError && (e.code === "unavailable" || e.status === 503) ? run : undefined,
              });
            }
          }
          if (!settled) {
            await loadFleet();
            setProjectRefreshSeq((n) => n + 1);
          }
        })();
      }
      run();
    },
    [loadFleet],
  );

  useEffect(() => {
    void loadFleet();
  }, [loadFleet]);

  // Live SSE event stream (cookie-authenticated).
  useEffect(() => {
    if (!session?.authenticated) return;
    const workerStates = new Map<string, string>();
    return api.subscribeEvents((ev: SSEEvent) => {
      let logEvent = !eventsPausedRef.current && ev.type !== "synced";
      if (logEvent && ev.type === "worker") {
        const key = `${ev.worker.online}:${ev.worker.draining ?? false}:${ev.worker.lead ?? false}:${ev.worker.version ?? ""}`;
        if (workerStates.get(ev.worker.id) === key) {
          logEvent = false;
        }
        workerStates.set(ev.worker.id, key);
      }
      if (logEvent) {
        const ts = new Date().toLocaleTimeString([], { hour12: false });
        setEventLog((prev) => [{ ts, ...describeEvent(ev) }, ...prev].slice(0, 200));
      }
      setBoxes((prev) => applyBoxEvent(prev, ev));
      setWorkers((prev) => applyWorkerEvent(prev, ev));
    }, setSseLive);
  }, [session?.authenticated, eventsSeq]);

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
      if (consoleState.open || promptOpen || (overlay && overlay.kind !== "shortcuts")) return;
      const tag = (document.activeElement?.tagName ?? "").toLowerCase();
      if (tag === "input" || tag === "textarea" || tag === "select") return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;

      if (e.key === "?") {
        e.preventDefault();
        setOverlay((o) => (o?.kind === "shortcuts" ? null : { kind: "shortcuts" }));
        return;
      }
      if (e.key === "Escape") {
        setOverlay((o) => (o?.kind === "shortcuts" ? null : o));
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
          setOverlay({ kind: "fork", box: activeBox });
        }
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [activeBox, route.page, consoleState.open, promptOpen, overlay, navigate]);

  const handleTokenLogin = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!tokenInput.trim()) return;
    setAuthError(null);
    try {
      const s = await api.loginWithToken(tokenInput.trim());
      setSession(s);
      setTokenInput("");
    } catch (err) {
      setAuthError(errText(err, "Sign-in failed"));
    }
  };

  const handleSignOut = async () => {
    try {
      await api.logout();
    } catch {
      // Ignore error.
    }
    // On the tailnet with api.tailscale_allow, Tailscale still signs this browser in.
    const after = await api.getSession().catch(() => null);
    if (after?.authenticated) {
      setSession(after);
      return;
    }
    setSession(null);
    setBoxes([]);
    setWorkers([]);
    setWorkersLoaded(false);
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
      notify(errText(err, "Failed to start thread"));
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
      <div className="flex min-h-dvh items-center justify-center bg-bg text-[12.5px] text-ink-3">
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
          <p className="mb-4 text-[12.5px] text-ink-2">
            Run <code className="font-mono text-ink">hutch web</code> for a one-time login link, or paste an API key below to start an HttpOnly browser session.
          </p>
          {authError && (
            <div className="mb-4 rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] text-err">
              {authError}
            </div>
          )}
          <form onSubmit={(e) => void handleTokenLogin(e)} className="space-y-3">
            <div>
              <label htmlFor="hutch-token" className="mb-1.5 block text-[11.5px] font-medium text-ink-2">
                API key
              </label>
              <input
                id="hutch-token"
                type="password"
                autoFocus
                value={tokenInput}
                onChange={(e) => setTokenInput(e.target.value)}
                placeholder="ht_..."
                className="h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
              />
            </div>
            <button
              type="submit"
              className="h-11 w-full rounded-[2px] bg-cta text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Sign in
            </button>
          </form>
        </div>
      </div>
    );
  }

  const runningCount = boxes.filter((b) => b.state === "running").length;
  // hutchd names a box's machine only when there are several; pages that show
  // it anyway look the name up rather than show the worker's ID.
  const withMachine = (b: Box): Box => {
    const name = workers.find((w) => w.id === b.worker)?.name;
    return b.machine || !name ? b : { ...b, machine: name };
  };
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
        className="mb-5 block w-full px-4 text-left text-ink"
      >
        <HutchWordmark className="h-auto w-full" />
      </button>

      <FleetMenu
        workers={workers}
        loaded={workersLoaded}
        onManage={() => navigate({ page: "machines" })}
        onAddMachine={() => {
          setMobileNavOpen(false);
          setOverlay({ kind: "addMachine" });
        }}
      />

      {/* Navigation */}
      <nav className="flex flex-1 flex-col pt-2">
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

      {/* Pinned bottom: who is signed in, then version, shortcuts and theme */}
      <div className="mt-6 border-t border-line">
        {session.auth_method === "tailscale" && session.tailscale ? (
          <PreviewTrigger delay={150}>
            <Button className="inset-focus block w-full cursor-default px-4 py-2.5 text-left data-hovered:bg-surface-2">
              <span className="block text-[11px] tracking-[0.06em] text-ink-3 uppercase">Tailscale</span>
              <span className="block truncate text-[12px] text-ink">{tailscaleName(session.tailscale)}</span>
            </Button>
            <Popover
              placement="top"
              offset={4}
              containerPadding={8}
              className="w-[calc(var(--trigger-width)-24px)] rounded-[2px] border border-line-2 bg-bg px-3 py-2 text-[11.5px] text-ink-2 shadow-lg outline-none"
            >
              api.tailscale_allow lets this device in, so there's no session to sign out of.
            </Popover>
          </PreviewTrigger>
        ) : (
          <div className="flex items-center gap-2 py-2.5 pr-2 pl-4">
            <span className="min-w-0 flex-1">
              <span className="block text-[11px] tracking-[0.06em] text-ink-3 uppercase">Signed in</span>
              <span className="block truncate text-[12px] text-ink">{session.token?.name || "API key"}</span>
            </span>
            <button
              type="button"
              onClick={() => void handleSignOut()}
              aria-label="Sign out"
              title={session.tailscale ? `Sign out; Tailscale signs you back in as ${tailscaleName(session.tailscale)}` : "Sign out"}
              className="flex h-9 w-9 shrink-0 items-center justify-center rounded-[2px] text-ink-3 hover:bg-err-bg hover:text-err"
            >
              <LogOut className="h-4.5 w-4.5" />
            </button>
          </div>
        )}

        <div className="flex h-11 items-center gap-3 border-t border-line pr-2 pl-4 text-[11.5px] text-ink-3">
          <span className="truncate">{version ? `hutchd ${version.split("-")[0]}` : "hutchd"}</span>
          <button type="button" onClick={() => setOverlay({ kind: "shortcuts" })} className="ml-auto hover:text-ink">
            ? keys
          </button>
          <div className="flex" role="group" aria-label="Theme">
            {(
              [
                ["light", "Light theme", <Sun key="sun" className="h-4 w-4" />],
                ["dark", "Dark theme", <Moon key="moon" className="h-4 w-4" />],
              ] as const
            ).map(([t, label, icon]) => (
              <button
                key={t}
                type="button"
                onClick={() => setTheme(t)}
                aria-label={label}
                aria-pressed={theme === t}
                title={label}
                className={`flex h-8 w-8 items-center justify-center rounded-[2px] ${
                  theme === t ? "bg-surface-3 text-ink" : "text-ink-3 hover:text-ink"
                }`}
              >
                {icon}
              </button>
            ))}
          </div>
        </div>
      </div>
    </div>
  );

  return (
    <div className="grid min-h-dvh grid-cols-1 bg-bg text-ink md:grid-cols-[248px_minmax(0,1fr)]">
      {/* Desktop full-height sticky sidebar */}
      <aside className="sticky top-0 hidden h-dvh overflow-y-auto border-r border-line bg-side pt-6 md:block">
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
          <aside className="h-full w-[248px] overflow-y-auto border-r border-line bg-side pt-5">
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
              setOverlay({ kind: "createBox" });
            }}
            className="inline-flex h-11 items-center gap-1 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink"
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
                <h1 className="text-[18px] font-medium tracking-[-0.01em] text-ink">Boxes</h1>
                <button
                  type="button"
                  onClick={() => {
                    setOverlay({ kind: "createBox" });
                  }}
                  className="hidden h-11 items-center gap-2 rounded-[2px] bg-cta px-5 text-[14px] font-medium text-cta-ink hover:bg-cta-hover md:inline-flex"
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
                    className="h-11 w-full rounded-[2px] border border-line-2 bg-bg pr-3.5 pl-10 text-[13.5px] text-ink placeholder-ink-3"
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
                onOpenFork={() => setOverlay({ kind: "fork", box: activeBox })}
                onOpenDelete={() => setOverlay({ kind: "delete", box: activeBox })}
                onOpenCreateKey={() => {
                  setOverlay({ kind: "createKey", box: activeBox.id });
                }}
                onOpenFiles={() => navigate({ page: "files", id: activeBox.id })}
                onOpenExec={() => setOverlay({ kind: "exec", box: activeBox })}
                onOpenResize={() => setOverlay({ kind: "resize", box: activeBox })}
                onOpenMove={() => setOverlay({ kind: "move", box: activeBox })}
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
                  className="mb-4 text-[12.5px] text-ink-2 hover:text-ink"
                >
                  ‹ Boxes
                </button>
                <div className="rounded-[2px] border border-line bg-surface p-8 text-center text-[12.5px] text-ink-3">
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
              isAdmin={session.token?.scopes.includes("admin") ?? false}
              onNotify={notify}
              onFork={(snap) => {
                const match = boxes.find((b) => b.id === snap.box);
                if (match) {
                  setOverlay({ kind: "fork", box: match });
                } else {
                  setOverlay({ kind: "restore", snapshot: snap });
                }
              }}
              onRestore={(snap) => setOverlay({ kind: "restore", snapshot: snap })}
            />
          )}

          {route.page === "machines" && (
            <MachinesPage
              workers={workers}
              boxes={boxes}
              canLogs={(session.token?.scopes.includes("admin") ?? false) && !session.token?.project}
              onAddMachine={() => setOverlay({ kind: "addMachine" })}
              onUpgrade={(targetVersion) =>
                runStreamingOp(
                  targetVersion ? `Upgrading machines to ${targetVersion}` : "Upgrading machines",
                  "Checkpointing running boxes before upgrading each machine.",
                  "/v1/upgrade",
                  targetVersion ? { version: targetVersion } : {},
                  { onDone: () => void loadFleet() },
                )
              }
              onReload={() => void loadFleet()}
              onLeadMoved={() => {
                void api.getSession().then(setSession, () => setSession(null));
                void api.health().then((h) => setVersion(h.version), () => {});
                setEventsSeq((n) => n + 1);
                setProjectRefreshSeq((n) => n + 1);
                void loadFleet();
              }}
              onNotify={notify}
            />
          )}

          {route.page === "projects" && (
            <ProjectsPage
              projects={projects}
              boxes={boxes}
              onAddProject={() => setOverlay({ kind: "addProject" })}
              onOpenProject={(pid) => navigate({ page: "project", id: pid })}
              onNewBoxForProject={(pid) => {
                setOverlay({ kind: "createBox", project: pid });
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
                setOverlay({ kind: "createBox", project: pid });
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
                setOverlay({ kind: "createKey" });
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
                notify(errText(e));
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
            if (activeOp.running) activeOp.onDetach?.();
            setActiveOp(null);
          }}
          onOpenBoxConsole={(b) => {
            setActiveOp(null);
            void openBoxWithShell(b);
          }}
        />
      )}

      {overlay?.kind === "addProject" && (
        <AddProjectModal
          onClose={close}
          onStartCreate={async (req) => {
            if (req.mode === "register") {
              const res = await api.createProject(req);
              close();
              await loadFleet();
              notify(`Registered ${res.project.id}`);
              navigate({ page: "project", id: res.project.id });
              return;
            }
            close();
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

      {overlay?.kind === "createBox" && (
        <CreateBoxModal
          projects={projects}
          boxes={boxes}
          agents={agents.filter((a) => a.authenticated).map((a) => a.name)}
          initialProject={overlay.project}
          onClose={close}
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

      {overlay?.kind === "fork" && (
        <ForkModal
          box={overlay.box}
          onClose={close}
          onForked={(forked) => {
            setBoxes((prev) => [forked, ...prev.filter((b) => b.id !== forked.id)]);
            navigate({ page: "box", id: forked.id });
            notify(`Forked ${overlay.box.id} → ${forked.id}`);
          }}
        />
      )}

      {overlay?.kind === "restore" && (
        <RestoreSnapshotModal
          snapshot={overlay.snapshot}
          onClose={close}
          onRestored={(box) => {
            setBoxes((prev) => [box, ...prev.filter((b) => b.id !== box.id)]);
            navigate({ page: "box", id: box.id });
            notify(`Restored ${overlay.snapshot.id} → ${box.id}`);
          }}
        />
      )}

      {overlay?.kind === "delete" && (
        <DeleteBoxModal
          box={overlay.box}
          onClose={close}
          onDeleted={() => {
            const id = overlay.box.id;
            setBoxes((prev) => prev.filter((b) => b.id !== id));
            navigate({ page: "boxes" });
            notify(`Deleted ${id}`);
          }}
        />
      )}

      {overlay?.kind === "createKey" && (
        <CreateKeyModal
          lockedBox={overlay.box}
          onClose={close}
          onCreated={() => setKeyRefreshSeq((n) => n + 1)}
        />
      )}

      {overlay?.kind === "addMachine" && <AddMachineModal workers={workers} onClose={close} />}

      {overlay?.kind === "exec" && <ExecDrawer box={boxes.find((b) => b.id === overlay.box.id) ?? overlay.box} onClose={close} />}
      {overlay?.kind === "resize" && (
        <ResizeModal
          box={overlay.box}
          onClose={close}
          onSubmit={(body) =>
            runStreamingOp(`Resize ${overlay.box.id}`, `POST /v1/boxes/${overlay.box.id}/resize`, `/v1/boxes/${encodeURIComponent(overlay.box.id)}/resize`, body)
          }
        />
      )}
      {overlay?.kind === "move" && (
        <MoveModal
          box={withMachine(overlay.box)}
          workers={workers}
          onClose={close}
          onSubmit={(body) =>
            runStreamingOp(`Move ${overlay.box.id}`, body.to ? `to ${body.to}` : "to any machine with room", `/v1/boxes/${encodeURIComponent(overlay.box.id)}/move`, body)
          }
        />
      )}

      {overlay?.kind === "shortcuts" && <ShortcutsModal onClose={close} />}

      {/* Toast */}
      {toast && (
        <div className="fixed right-5 bottom-5 z-50 rounded-[2px] border border-accent-line bg-accent-bg px-3.5 py-2 text-[12px] text-ink">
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
  right?: string | undefined;
  liveDot?: boolean | undefined;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`inset-focus flex h-11 w-full items-center gap-3 border-l-2 pr-4 pl-[calc(1rem+1px)] text-left text-[14px] transition ${
        active
          ? "border-accent bg-accent-bg font-medium text-ink"
          : "border-transparent text-ink-2 hover:bg-surface-2 hover:text-ink"
      }`}
    >
      <span className={active ? "text-ink" : "text-ink-2"}>{icon}</span>
      <span className="truncate">{label}</span>
      {right && <span className="ml-auto font-mono text-[11.5px] text-ink-3">{right}</span>}
      {liveDot !== undefined && (
        <span className={`ml-auto h-2 w-2 rounded-full ${liveDot ? "bg-ok-dot" : "bg-ink-3"}`} />
      )}
    </button>
  );
}
