import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useDialog } from "./lib/dialogs";
import { modalOpen } from "./lib/modals";
import { type Message, notify, offerUpdate, toasts } from "./lib/toasts";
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
  PixelSend as Send,
  PixelSignal as Activity,
  PixelSliders as SlidersHorizontal,
  PixelRobot as Robot,
  PixelSun as Sun,
} from "./components/PixelIcons";
import {
  api,
  APIError,
  type Box,
  type OperationInfo,
  type OpStreamEvent,
  type Environment,
  type SessionInfo,
  type SSEEvent,
  type Thread,
  type Worker,
  errText,
  onAccessDoubt,
} from "./lib/api";
import { applyTheme, loadTheme, type Theme } from "./lib/theme";
import { tailscaleName } from "./lib/tailnet";
import { AccessPage } from "./components/AccessPage";
import { applyBoxEvent, applyOperationEvent, applyWorkerEvent, boxesToCome, describeEvent, withWarnings } from "./lib/fleet";
import { withheldSummary } from "./lib/configEffective";
import { MCP_OAUTH_SESSION_KEY } from "./components/MCPServersCards";
import { Toasts } from "./components/Toasts";
import { UserLayerPage } from "./components/UserLayerPage";
import { BoxDetailPage, BoxSkeleton } from "./components/BoxDetailPage";
import { BoxesPage } from "./components/BoxList";
import { ConsoleDrawer } from "./components/ConsoleDrawer";
import { IconButton } from "./components/Buttons";
import { FleetMenu } from "./components/FleetMenu";
import { Loading, SkeletonLine, Spinner } from "./components/Loading";
import { AddDesktopModal, ExecDrawer, MoveModal, ResizeModal } from "./components/BoxOps";
import { useOpenDesktop } from "./components/DesktopButton";
import { FileBrowser, FilesSkeleton } from "./components/FileBrowser";
import { GitSkeleton, GitView } from "./components/GitView";
import {
  AddMachineModal,
  CreateBoxModal,
  RunOnceModal,
  CreateKeyModal,
  DeleteBoxModal,
  ForkModal,
  ShortcutsModal,
} from "./components/Modals";
import { AddEnvironmentModal } from "./components/AddEnvironmentModal";
import { PromptDrawer } from "./components/PromptDrawer";
import { parseLocation, routeToPath, type Route } from "./lib/routes";
import { forgetCommands } from "./lib/run";
import { EnvironmentDetailPage, EnvironmentsPage } from "./components/EnvironmentsView";
import { SidePanel } from "./components/SidePanel";
import { SaveSnapshotModal, SnapshotsPage, useSnapshots } from "./components/Snapshots";
import { OperationLogDrawer, type ActiveOperation } from "./components/OperationLog";
import {
  AgentsPage,
  ConfigPage,
  EventsPage,
  WebhooksPage,
  MachinesPage,
  type EventRow,
} from "./components/SecondaryPages";
import { Environments } from "./lib/environmentNames";
import { createEnvironmentBody, environmentURL } from "./lib/environments";

type Overlay =
  | { kind: "createBox"; environment?: string | undefined; snapshot?: string | undefined }
  | { kind: "saveSnapshot"; box: Box }
  | { kind: "addEnvironment" }
  | { kind: "runOnce" }
  | { kind: "fork"; box: Box }
  | { kind: "delete"; box: Box }
  | { kind: "createKey"; box?: string | undefined }
  | { kind: "addMachine" }
  | { kind: "shortcuts" }
  | { kind: "exec"; box: Box }
  | { kind: "resize"; box: Box }
  | { kind: "addDesktop"; box: Box }
  | { kind: "move"; box: Box };

const SHELL_HINT_KEY = "hutch.shell";

interface ShellHint {
  isAdmin: boolean;
  canLogs: boolean;
}

function readShellHint(): ShellHint | null {
  try {
    const raw = window.sessionStorage.getItem(SHELL_HINT_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Partial<ShellHint>;
    return { isAdmin: Boolean(parsed.isAdmin), canLogs: Boolean(parsed.canLogs) };
  } catch {
    return null;
  }
}

function shellHintFromSession(s: SessionInfo | null): ShellHint | null {
  if (!s?.authenticated) return null;
  const isAdmin = s.token?.scopes.includes("admin") ?? false;
  return { isAdmin, canLogs: isAdmin && !s.token?.environment };
}

function writeShellHint(s: SessionInfo | null): ShellHint | null {
  const hint = shellHintFromSession(s);
  try {
    if (hint) window.sessionStorage.setItem(SHELL_HINT_KEY, JSON.stringify(hint));
    else window.sessionStorage.removeItem(SHELL_HINT_KEY);
  } catch {
    // Ignore storage errors (private browsing, etc.).
  }
  return hint;
}

function currentLocation() {
  return parseLocation(window.location);
}

function HutchLogo({ className }: { className: string }) {
  return (
    <svg viewBox="0 0 100 100" fill="currentColor" role="img" aria-label="Hutch" className={className}>
      <path d="M2 38L32 8H58V22L36 44V72L16 92H2ZM98 62L68 92H42V78L64 56V28L84 8H98Z" />
    </svg>
  );
}

interface WatchedOp {
  title: string;
  subtitle: string;
  /** The button of the toast that says it's done, instead of the log's. */
  open?: ((ev: OpStreamEvent) => Message["action"]) | undefined;
  toast?: string;
  text?: string;
}

const TEMPLATE_WORK = new Set(["environment_create", "template_box", "template_build", "template_publish"]);

function doneMessage(ev: OpStreamEvent): string {
  if (ev.template) return `Published template v${ev.template.version} (${ev.template.box})`;
  if (ev.checks) {
    const fails = ev.checks.checks.filter((c) => c.status === "fail").length;
    return fails > 0 ? `Doctor found ${fails} ${fails === 1 ? "problem" : "problems"}.` : "Template doctor checks passed.";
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
  if (ev.box) {
    const ready = ev.thread_error ? `Ready: ${ev.box.id}, but its agent didn't start: ${ev.thread_error}` : `Ready: ${ev.box.id}`;
    return withWarnings(ready, ev.box);
  }
  return "Completed.";
}

export function App() {
  // The Agents page's tab, kept across reloads.
  const [agentsTab, setAgentsTabState] = useState<"providers" | "github">(() => {
    try {
      return localStorage.getItem("hutch.agentsTab") === "github" ? "github" : "providers";
    } catch {
      return "providers";
    }
  });
  const setAgentsTab = (tab: "providers" | "github") => {
    setAgentsTabState(tab);
    try {
      localStorage.setItem("hutch.agentsTab", tab);
    } catch {
      // Ignore storage restriction.
    }
  };
  const [theme, setTheme] = useState<Theme>(() => loadTheme());
  const [session, setSession] = useState<SessionInfo | null>(null);
  const [authChecking, setAuthChecking] = useState(true);
  // On refresh of an authenticated tab, render the shell immediately with skeletons
  // instead of flashing a blank screen while getSession() resolves.
  const [shellHint, setShellHint] = useState<ShellHint | null>(() => (currentLocation().loginCode ? null : readShellHint()));
  const optimisticShell = shellHint !== null;
  const [tokenInput, setTokenInput] = useState("");
  const [authError, setAuthError] = useState<string | null>(null);
  const [signedOutNotice, setSignedOutNotice] = useState("");

  const [route, setRoute] = useState<Route>(() => currentLocation().route);
  const [version, setVersion] = useState("");
  const [boxes, setBoxes] = useState<Box[]>([]);
  const [workers, setWorkers] = useState<Worker[]>([]);
  // The first fleet load has come back, so an empty list means there are none.
  const [fleetLoaded, setFleetLoaded] = useState(false);
  const [environments, setEnvironments] = useState<Environment[]>([]);
  const environmentsByID = useMemo(() => new Map(environments.map((e) => [e.id, e])), [environments]);
  const [sseLive, setSseLive] = useState(false);
  const [eventsPaused, setEventsPaused] = useState(false);
  const [eventLog, setEventLog] = useState<EventRow[]>([]);
  // Bumped when the console reaches a new lead: the event stream starts over there.
  const [eventsSeq, setEventsSeq] = useState(0);

  const [mobileNavOpen, setMobileNavOpen] = useState(false);

  const [consoleState, setConsoleState] = useState<{ open: boolean; box?: Box | undefined; thread?: number | undefined }>({ open: false });
  const [promptOpen, setPromptOpen] = useState(false);
  const [activeOp, setActiveOp] = useState<ActiveOperation | null>(null);
  const [openDesktop, desktopDialog] = useOpenDesktop(notify);
  // What is running on hutchd, whoever started it and whether or not its log is open.
  const [operations, setOperations] = useState<OperationInfo[]>([]);
  // The one dialog or drawer open over the page, if any.
  const { value: overlay, key: overlayKey, show: setOverlay, close } = useDialog<Overlay>();
  const [environmentRefreshSeq, setEnvironmentRefreshSeq] = useState(0);
  const [keyRefreshSeq, setKeyRefreshSeq] = useState(0);

  const eventsPausedRef = useRef(eventsPaused);
  eventsPausedRef.current = eventsPaused;

  const mcpCallbackDone = useRef(false);
  useEffect(() => {
    if (route.page !== "mcp-callback" || !session || mcpCallbackDone.current) return;
    mcpCallbackDone.current = true;
    const raw = sessionStorage.getItem(MCP_OAUTH_SESSION_KEY);
    sessionStorage.removeItem(MCP_OAUTH_SESSION_KEY);
    const finish = async () => {
      try {
        if (!raw) throw new Error("MCP sign-in session not found");
        const saved = JSON.parse(raw) as { session_id: string; name: string };
        const entry = await api.completeMCPOAuth(saved.session_id, window.location.href);
        notify(`Signed in to MCP server ${entry.name}`);
      } catch (err) {
        notify(errText(err, "Could not complete MCP sign-in"));
      } finally {
        window.history.replaceState(null, "", routeToPath({ page: "agents" }));
        setRoute({ page: "agents" });
      }
    };
    void finish();
  }, [route.page, session]);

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
  // Run health() in parallel so it never blocks session checks.
  useEffect(() => {
    let cancelled = false;
    void api
      .health()
      .then((h) => {
        if (!cancelled) setVersion(h.version);
      })
      .catch(() => {});

    const init = async () => {
      try {
        const parsed = currentLocation();
        if (parsed.loginCode) {
          window.history.replaceState(null, "", "/boxes");
          const s = await api.loginWithCode(parsed.loginCode);
          if (!cancelled) {
            setShellHint(writeShellHint(s));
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
          setShellHint(writeShellHint(s));
          setSession(s);
          setAuthChecking(false);
        }
      } catch (e) {
        if (e instanceof APIError && e.status === 401) forgetCommands();
        if (!cancelled) {
          setShellHint(writeShellHint(null));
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

  const canLoadFleet = Boolean(session?.authenticated) || (authChecking && optimisticShell);
  const snapshots = useSnapshots(canLoadFleet, environmentRefreshSeq);

  const loadFleet = useCallback(async () => {
    if (!canLoadFleet) return;
    try {
      const [boxList, workerList, environmentList] = await Promise.all([
        api.listBoxes(),
        api.listWorkers().catch(() => [] as Worker[]),
        api.listEnvironments().catch(() => [] as Environment[]),
      ]);
      setBoxes(boxList.filter((b) => b.kind !== "version" && b.kind !== "template"));
      setWorkers(workerList);
      setFleetLoaded(true);
      setEnvironments(environmentList);
    } catch {
      // Handled per-view if needed.
    }
  }, [canLoadFleet]);

  /** Runs endpoint and shows its log, or shows that of an operation already running. */
  const runStreamingOp = useCallback(
    (
      title: string,
      subtitle: string,
      endpoint: string | OperationInfo,
      body: Record<string, unknown> = {},
      opts?: { onDone?: ((ev: OpStreamEvent) => void) | undefined},
    ) => {
      function run() {
        const controller = new AbortController();
        const { signal } = controller;
        const stopped = () => signal.aborted;
        const past = typeof endpoint !== "string" && endpoint.state !== "running"; // only its log is left to show
        let opId = typeof endpoint === "string" ? "" : endpoint.id;
        let settled = false as boolean;
        let following = typeof endpoint !== "string"; // reattached: the stream replays the kept output from its start
        const update = (patch: Partial<ActiveOperation>) => setActiveOp((prev) => (prev ? { ...prev, ...patch } : prev));
        let ahead = 0; // how far this clock is ahead of hutchd's
        const addLog = (text: string, printed = Date.now()) =>
          setActiveOp((prev) => (prev ? { ...prev, logs: [...prev.logs, { text, at: printed }] } : prev));

        // Cancel stops the operation on hutchd; closing the dialog only stops following.
        const cancel = async () => {
          update({ onCancel: undefined, canceling: true });
          try {
            await api.cancelOperation(opId);
          } catch (e) {
            if (!(e instanceof APIError && e.status === 409)) addLog(`Cancel failed: ${errText(e)}\n`);
          }
          const info = await api.getOperation(opId).catch(() => null);
          if (settled) return;
          if (info && info.state !== "running") {
            controller.abort();
            await settle(info.state === "done" ? { type: "done", ...info.result } : { type: "error", error: info.error || info.state }, info);
          } else {
            update({ onCancel: () => void cancel(), canceling: false });
          }
        };

        const onEvent = (ev: OpStreamEvent) => {
          if (ev.type === "operation" && ev.id) {
            opId = ev.id;
            if (ev.at) ahead = Date.now() - Date.parse(ev.at);
            setActiveOp((prev) =>
              prev
                ? { ...prev, opId, reconnecting: false, logs: following ? [] : prev.logs, onCancel: past ? undefined : () => void cancel() }
                : prev,
            );
          } else if (ev.type === "log" && ev.text) {
            addLog(ev.text, ev.at ? Date.parse(ev.at) + ahead : undefined);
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
              partial: !!(ev.thread_error || ev.box?.warnings?.length || ev.upgrade?.skipped?.length),
              checks: ev.checks?.checks,
              resultBox: past ? undefined : ev.box,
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
                onRetry: typeof endpoint === "string" ? run : undefined,
              });
            } else {
              update({ running: false, reconnecting: false, onCancel: undefined, error: ev.error || info?.error || "Operation failed" });
              // Template work that fails leaves its box up, to look into.
              if (!past && info?.box && TEMPLATE_WORK.has(info.kind)) {
                void api.getBox(info.box).then(
                  (box) => box.state === "running" && setActiveOp((prev) => (prev?.opId === opId ? { ...prev, resultBox: box } : prev)),
                  () => undefined,
                );
              }
            }
          }
          if (past) return;
          await loadFleet();
          setEnvironmentRefreshSeq((n) => n + 1);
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
          ...(following && { reopened: true, opId, onCancel: past ? undefined : () => void cancel() }),
        });
        void (async () => {
          try {
            let ev: OpStreamEvent | null = null;
            try {
              ev = await (typeof endpoint === "string"
                ? api.streamOperation(endpoint, body, { signal, onEvent })
                : api.followOperation(opId, { signal, onEvent }));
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
            setEnvironmentRefreshSeq((n) => n + 1);
          }
        })();
      }
      run();
    },
    [loadFleet],
  );

  // The operations started here whose end is still to be told.
  const watched = useRef(new Map<string, WatchedOp>());
  const openLog = useRef("");
  openLog.current = activeOp?.opId ?? "";

  const watchOp = useCallback(
    async (id: string) => {
      const w = watched.current.get(id);
      if (!w) return;
      const op = await api.getOperation(id).catch(() => null);
      if (!op || watched.current.get(id) !== w) return;
      const action = { label: "View log", onPress: () => void api.getOperation(id).then((now) => runStreamingOp(w.title, w.subtitle, now), (e: unknown) => notify(errText(e))) };
      if (op.state === "running") {
        const now = op.waiting || op.progress;
        const text = now ? `${w.title}: ${now}` : `${w.title}...`;
        if (w.text === text) return;
        if (w.toast) toasts.close(w.toast);
        w.text = text;
        w.toast = toasts.add({ text, running: true, action });
        return;
      }
      watched.current.delete(id);
      if (w.toast) toasts.close(w.toast);
      if (openLog.current === id) return; // it says so itself
      if (op.state === "done") {
        const ev: OpStreamEvent = { type: "done", ...op.result };
        toasts.add({ text: doneMessage(ev), action: w.open?.(ev) ?? action }, { timeout: 15_000 });
      } else {
        const why = op.state === "interrupted" ? "hutchd restarted before it finished" : op.error || op.state;
        toasts.add({ text: `${w.title} failed: ${why}`, action });
      }
    },
    [runStreamingOp],
  );

  /** Starts endpoint's operation, and says how it goes in toasts that open its log. */
  const runInBackground = useCallback(
    async (title: string, subtitle: string, endpoint: string, body: Record<string, unknown>, open?: WatchedOp["open"]) => {
      const starting = toasts.add({ text: `${title}...`, running: true });
      const controller = new AbortController();
      let id = "";
      try {
        await api.streamOperation(endpoint, body, {
          signal: controller.signal,
          onEvent: (ev) => {
            if (ev.type !== "operation" || !ev.id) return;
            id = ev.id;
            controller.abort(); // it goes on by itself
          },
        });
      } catch (e) {
        if (!id) toasts.add({ text: `${title} failed: ${errText(e)}` });
      }
      toasts.close(starting);
      if (!id) return;
      watched.current.set(id, { title, subtitle, open });
      await watchOp(id);
    },
    [watchOp],
  );

  useEffect(() => {
    void loadFleet();
  }, [loadFleet]);

  /** Applies ev to the boxes and to the terminal's, which the list leaves out when it's a template box. */
  const applyBoxes = useCallback((ev: SSEEvent) => {
    setBoxes((prev) => applyBoxEvent(prev, ev));
    setConsoleState((prev) => {
      const box = prev.box && applyBoxEvent([prev.box], ev).find((b) => b.id === prev.box?.id);
      return box && box !== prev.box ? { ...prev, box } : prev;
    });
  }, []);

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
      applyBoxes(ev);
      setWorkers((prev) => applyWorkerEvent(prev, ev));
      setOperations((prev) => applyOperationEvent(prev, ev));
      // An environment's page lists its boxes.
      if (ev.type === "box_removed" || (ev.type === "box" && ev.box.creating)) setEnvironmentRefreshSeq((n) => n + 1);
      if (ev.type === "operation") void watchOp(ev.operation.id);
      // What it made shows whether or not its log was still open.
      if (ev.type === "operation" && ev.operation.state !== "running") {
        void loadFleet();
        setEnvironmentRefreshSeq((n) => n + 1);
      }
    }, (live) => {
      setSseLive(live);
      // The stream starts with the ones still running.
      if (live) {
        // An upgrade restarts hutchd, which ends the stream.
        void offerUpdate();
        setOperations([]);
        for (const id of watched.current.keys()) void watchOp(id);
      }
    });
  }, [session?.authenticated, eventsSeq, loadFleet, applyBoxes, watchOp]);

  const activeBox = useMemo(() => {
    if (route.page === "box" || route.page === "git" || route.page === "files") {
      return boxes.find((b) => b.id === route.id) ?? null;
    }
    return null;
  }, [boxes, route]);

  // The menu is for narrow windows; in a wider one the sidebar is back.
  useEffect(() => {
    if (!mobileNavOpen) return;
    const wide = window.matchMedia("(min-width: 768px)");
    const close = () => setMobileNavOpen(false);
    wide.addEventListener("change", close);
    return () => wide.removeEventListener("change", close);
  }, [mobileNavOpen]);

  // Global keyboard shortcuts (ignored when typing or when overlays are open).
  useEffect(() => {
    let gPrefix = false;
    let gTimer: number | null = null;

    const onKeyDown = (e: KeyboardEvent) => {
      if (consoleState.open || promptOpen || activeOp || (overlay?.kind !== "shortcuts" && modalOpen())) return;
      const tag = (document.activeElement?.tagName ?? "").toLowerCase();
      if (tag === "input" || tag === "textarea" || tag === "select") return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;

      if (e.key === "?") {
        e.preventDefault();
        if (overlay?.kind === "shortcuts") close();
        else setOverlay({ kind: "shortcuts" });
        return;
      }
      if (e.key === "Escape") {
        if (overlay?.kind === "shortcuts") close();
        return;
      }
      if (gPrefix) {
        gPrefix = false;
        if (gTimer) window.clearTimeout(gTimer);
        const map: Partial<Record<string, Route>> = {
          b: { page: "boxes" },
          m: { page: "machines" },
          p: { page: "environments" },
          k: { page: "access" },
          a: { page: "agents" },
          l: { page: "user-layer" },
          e: { page: "events" },
          w: { page: "webhooks" },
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
  }, [activeBox, route.page, consoleState.open, promptOpen, activeOp, overlay, setOverlay, close, navigate]);

  const handleTokenLogin = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!tokenInput.trim()) return;
    setAuthError(null);
    try {
      const s = await api.loginWithToken(tokenInput.trim());
      setShellHint(writeShellHint(s));
      setSession(s);
      setSignedOutNotice("");
      setTokenInput("");
    } catch (err) {
      setAuthError(errText(err, "Sign-in failed"));
    }
  };

  const showSignIn = useCallback(() => {
    forgetCommands();
    setShellHint(writeShellHint(null));
    setSession(null);
    setBoxes([]);
    setWorkers([]);
    setFleetLoaded(false);
  }, []);

  // One question at a time, however many connections went at once.
  const askingSession = useRef<Promise<void> | null>(null);
  useEffect(
    () =>
      onAccessDoubt(() => {
        askingSession.current ??= api
          .getSession()
          .then(
            (s) => {
              setShellHint(writeShellHint(s));
              setSession(s);
            },
            (e: unknown) => {
              // Anything but a refusal says nothing: hutchd may be restarting.
              if (e instanceof APIError && (e.status === 401 || e.status === 403)) showSignIn();
            },
          )
          .finally(() => {
            askingSession.current = null;
          });
      }),
    [showSignIn],
  );

  const handleSignOut = async () => {
    try {
      await api.logout();
    } catch {
    }
    await recheckSignIn();
  };

  // Whether this browser is still signed in, after a sign-out that may have been its own.
  const recheckSignIn = async () => {
    // On the tailnet with api.tailscale_allow, Tailscale still signs this browser in.
    const after = await api.getSession().catch(() => null);
    if (after?.authenticated) {
      setShellHint(writeShellHint(after));
      setSession(after);
      return true;
    }
    showSignIn();
    return false;
  };

  const handleWake = async (box: Box) => {
    try {
      const updated = await api.wakeBox(box.id);
      applyBoxes({ type: "box", box: updated });
      notify(`Woke ${box.id}`);
    } catch (err) {
      notify(errText(err, `Failed to wake ${box.id}`), 10_000);
    }
  };

  const handleSleep = async (box: Box) => {
    try {
      const updated = await api.sleepBox(box.id);
      setBoxes((prev) => prev.map((b) => (b.id === updated.id ? { ...b, ...updated } : b)));
      notify(`Put ${box.id} to sleep`);
    } catch (err) {
      notify(errText(err, `Failed to put ${box.id} to sleep`), 10_000);
    }
  };

  const addBoxes = (made: Box[]) => {
    setBoxes((prev) => [...made, ...prev.filter((b) => !made.some((m) => m.id === b.id))]);
    setEnvironmentRefreshSeq((n) => n + 1);
  };

  const madeBox = (text: string, box: Box, thread?: number): Message => {
    addBoxes([box]);
    const onPress = () => {
      navigate({ page: "box", id: box.id });
      if (thread !== undefined) setConsoleState({ open: true, box, thread });
    };
    return { text: withWarnings(text, box), action: { label: "Open", onPress } };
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
      applyBoxes({ type: "thread", thread: th });
      return th;
    } catch (err) {
      notify(errText(err, "Failed to start thread"));
      return null;
    }
  };

  /** Opens the terminal in place of the log, if it came from one. */
  const openConsole = (at: { box: Box; thread?: number | undefined }) => {
    setActiveOp(null);
    setConsoleState({ open: true, ...at });
  };

  const openBoxWithShell = async (box: Box) => {
    // A template box isn't in the list, and the page's copy may be old.
    const live = boxes.find((b) => b.id === box.id) ?? (await api.getBox(box.id).catch(() => box));
    if (live.state !== "running") {
      openConsole({ box: live });
      return;
    }
    const existing = (live.threads ?? []).at(0);
    if (existing) {
      openConsole({ box: live, thread: existing.n });
      return;
    }
    const th = await handleNewThread(live);
    openConsole({ box: th ? { ...live, threads: [th] } : live, thread: th?.n });
  };

  // Sign-in Gate (pure black / pure white)
  if (authChecking && !optimisticShell) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-bg">
        <Loading />
      </div>
    );
  }

  if (!authChecking && !session?.authenticated) {
    return (
      <div className="flex min-h-dvh items-center justify-center bg-bg p-4 text-ink">
        <div className="w-full max-w-[400px] rounded-[2px] border border-line-2 bg-surface p-6">
          <div className="mb-6 flex items-center text-ink">
            <HutchLogo className="h-12 w-auto" />
          </div>
          <p className="mb-4 text-ui-body text-ink-2">
            Run <code className="font-mono text-ink">hutch web</code> for a one-time login link, or paste an API key below to start an HttpOnly browser session.
          </p>
          {signedOutNotice && <p className="mb-4 text-ui-meta text-ink">{signedOutNotice}</p>}
          {authError && (
            <div className="mb-4 rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
              {authError}
            </div>
          )}
          <form onSubmit={(e) => void handleTokenLogin(e)} className="space-y-3">
            <div>
              <label htmlFor="hutch-token" className="mb-1.5 block text-ui-meta font-medium text-ink-2">
                API key
              </label>
              <input
                id="hutch-token"
                type="password"
                autoFocus
                value={tokenInput}
                onChange={(e) => setTokenInput(e.target.value)}
                placeholder="ht_..."
                className="ui-field w-full border border-line-2 bg-bg px-3.5 font-mono text-ink placeholder-ink-3"
              />
            </div>
            <button
              type="submit"
              className="h-11 w-full rounded-[2px] bg-cta text-ui-body font-medium text-cta-ink hover:bg-cta-hover"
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
  const countSkeleton = <SkeletonLine width="22px" className="h-[11px]" />;
  const fleetMenu = (
    <FleetMenu
      workers={workers}
      loaded={fleetLoaded}
      onManage={() => navigate({ page: "machines" })}
      onAddMachine={() => {
        setMobileNavOpen(false);
        setOverlay({ kind: "addMachine" });
      }}
    />
  );
  const sidebarContent = (
    <div className="flex flex-1 flex-col">
      {/* Navigation */}
      <nav className="flex flex-1 flex-col gap-0.5 px-2 pt-2">
        <NavItem
          active={route.page === "boxes" || route.page === "box" || route.page === "git" || route.page === "files"}
          onClick={() => navigate({ page: "boxes" })}
          icon={<PixelBox className="h-6 w-6" />}
          label="Boxes"
          right={fleetLoaded ? `${runningCount}/${boxes.length}` : countSkeleton}
        />
        <NavItem
          active={route.page === "environments" || route.page === "environment"}
          onClick={() => navigate({ page: "environments" })}
          icon={<FolderGit2 className="h-6 w-6" />}
          label="Environments"
          right={!fleetLoaded ? countSkeleton : environments.length > 0 ? String(environments.length) : undefined}
        />
        <NavItem
          active={route.page === "snapshots"}
          onClick={() => navigate({ page: "snapshots" })}
          icon={<Camera className="h-6 w-6" />}
          label="Snapshots"
          right={snapshots[0].status === "loading" && !snapshots[0].data ? countSkeleton : snapshots[0].data?.length ? String(snapshots[0].data.length) : undefined}
        />
        <NavItem
          active={route.page === "access"}
          onClick={() => navigate({ page: "access" })}
          icon={<KeyRound className="h-6 w-6" />}
          label="Access"
        />
        <NavItem
          active={route.page === "agents" || route.page === "user-layer"}
          onClick={() => navigate({ page: "agents" })}
          icon={<Robot className="h-6 w-6" />}
          label="Agents"
        />
        <NavItem
          active={route.page === "events"}
          onClick={() => navigate({ page: "events" })}
          icon={<Activity className="h-6 w-6" />}
          label="Events"
          liveDot={sseLive}
        />
        <NavItem
          active={route.page === "webhooks"}
          onClick={() => navigate({ page: "webhooks" })}
          icon={<Send className="h-6 w-6" />}
          label="Webhooks"
        />
        <NavItem
          active={route.page === "config"}
          onClick={() => navigate({ page: "config" })}
          icon={<SlidersHorizontal className="h-6 w-6" />}
          label="Config"
        />
      </nav>

      {/* Pinned bottom: who is signed in, then version, shortcuts and theme */}
      <div className="mx-2 mt-6 border-t border-line py-1">
        {!session ? (
          <div className="px-2 py-2.5">
            <span className="flex h-[1.45em] items-center text-ui-caption">
              <SkeletonLine width="42%" className="opacity-60" />
            </span>
            <span className="flex h-[1.45em] items-center text-ui-meta">
              <SkeletonLine width="68%" />
            </span>
          </div>
        ) : session.auth_method === "tailscale" && session.tailscale ? (
          <PreviewTrigger delay={150}>
            <Button className="inset-focus block w-full cursor-default rounded-[2px] px-2 py-2.5 text-left data-hovered:bg-surface-3">
              <span className="block text-ui-caption tracking-[0.06em] text-ink-3 uppercase">Tailscale</span>
              <span className="block truncate text-ui-meta text-ink">{tailscaleName(session.tailscale)}</span>
            </Button>
            <Popover
              placement="top"
              offset={4}
              containerPadding={8}
              className="w-(--trigger-width) rounded-[2px] border border-line-2 bg-bg px-3 py-2 text-ui-meta text-ink-2 shadow-lg outline-none"
            >
              api.tailscale_allow lets this device in, so there's no session to sign out of.
            </Popover>
          </PreviewTrigger>
        ) : (
          <div className="flex items-center gap-2 py-2.5 pl-2">
            <span className="min-w-0 flex-1">
              <span className="block text-ui-caption tracking-[0.06em] text-ink-3 uppercase">Signed in</span>
              <span className="block truncate text-ui-meta text-ink">{session.token?.name || "API key"}</span>
            </span>
            <button
              type="button"
              onClick={() => void handleSignOut()}
              aria-label="Sign out"
              title={session.tailscale ? `Sign out; Tailscale signs you back in as ${tailscaleName(session.tailscale)}` : "Sign out"}
              className="flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] text-ink-3 hover:bg-err-bg hover:text-err"
            >
              <LogOut className="h-6 w-6" />
            </button>
          </div>
        )}

        <div className="border-t border-line py-1">
          <div className="flex overflow-hidden rounded-[2px] border border-line-2" role="group" aria-label="Theme">
            {(
              [
                ["light", "Light", <Sun key="sun" className="h-5 w-5" />],
                ["dark", "Dark", <Moon key="moon" className="h-5 w-5" />],
              ] as const
            ).map(([t, label, icon]) => (
              <button
                key={t}
                type="button"
                onClick={() => setTheme(t)}
                aria-pressed={theme === t}
                className={`inset-focus flex h-10 flex-1 items-center justify-center gap-2 text-ui-meta ${
                  theme === t ? "bg-surface-3 font-medium text-ink" : "text-ink-3 hover:text-ink"
                }`}
              >
                {icon}
                {label}
              </button>
            ))}
          </div>
        </div>

        <div className="flex h-11 items-center gap-3 border-t border-line px-2 text-ui-meta text-ink-3">
          <span className="truncate">{version ? `hutchd ${version.split("-")[0]}` : "hutchd"}</span>
          <button type="button" onClick={() => setOverlay({ kind: "shortcuts" })} className="ml-auto whitespace-nowrap hover:text-ink">
            ? keys
          </button>
        </div>
      </div>
    </div>
  );

  // The small screen's top bar, the same over the page and its menu.
  const mobileBar = (
    <header className="sticky top-0 z-30 flex h-13 items-center gap-1 border-b border-line bg-bg px-4 md:hidden">
      {/* Pulled out so the icon, not its hover frame, lines up with the page. */}
      <div className="-ml-2.5 flex">
        <IconButton icon={mobileNavOpen ? <X /> : <Menu />} label="Menu" onClick={() => setMobileNavOpen((v) => !v)} />
      </div>
      <HutchLogo className="h-7 w-auto" />
    </header>
  );

  return (
    <Environments.Provider value={environmentsByID}>
    <div className="grid min-h-dvh grid-cols-1 bg-bg text-ink md:grid-cols-[248px_minmax(0,1fr)]">
      {/* Desktop full-height sticky sidebar */}
      <aside className="sidebar sticky top-0 hidden h-dvh overflow-y-auto border-r border-line bg-side pt-4 md:block">
        <div className="flex min-h-full flex-col">
          <div className="flex items-center gap-3 pr-2 pl-4">
            <button type="button" onClick={() => navigate({ page: "boxes" })} className="shrink-0">
              <HutchLogo className="h-10 w-auto" />
            </button>
            <div className="min-w-0 flex-1">{fleetMenu}</div>
          </div>
          {sidebarContent}
        </div>
      </aside>

      {/* Small-screen menu */}
      {mobileNavOpen && (
        <SidePanel label="Menu" side="left" onClose={() => setMobileNavOpen(false)} className="sidebar w-[248px] bg-side!">
          {mobileBar}
          <div className="flex min-h-0 flex-1 flex-col overflow-y-auto pt-5">
            <div className="mx-2">{fleetMenu}</div>
            {sidebarContent}
          </div>
        </SidePanel>
      )}

      <div className="flex min-w-0 flex-col">
        {mobileBar}

        <main className="flex-1 px-4 py-5 sm:px-6 sm:py-6 lg:px-7 lg:py-6">
          {/* Boxes list */}
          {route.page === "boxes" && (
            <BoxesPage
              loaded={fleetLoaded}
              boxes={boxes}
              toCome={boxesToCome(operations, boxes)}
              onOpen={(id) => navigate({ page: "box", id })}
              onNew={() => setOverlay({ kind: "createBox" })}
              onRunOnce={() => setOverlay({ kind: "runOnce" })}
              onChanged={() => void loadFleet()}
            />
          )}

          {/* A box's pages, until it's here */}
          {(route.page === "box" || route.page === "git" || route.page === "files") &&
            !activeBox &&
            (fleetLoaded ? (
              <div className="w-full">
                <button
                  type="button"
                  onClick={() => navigate({ page: "boxes" })}
                  className="mb-5 inline-flex items-center gap-2 text-ui-body text-ink-2 hover:text-ink"
                >
                  ‹ Boxes
                </button>
                <div className="rounded-[2px] bg-surface p-8 text-center text-ui-body text-ink-3">
                  Box <span className="font-mono text-ink">{route.id}</span> not found.
                </div>
              </div>
            ) : route.page === "git" ? (
              <GitSkeleton id={route.id} onBack={() => navigate({ page: "box", id: route.id })} />
            ) : route.page === "files" ? (
              <FilesSkeleton id={route.id} onBack={() => navigate({ page: "box", id: route.id })} />
            ) : (
              <BoxSkeleton
                id={route.id}
                tab={route.tab}
                onTab={(tab) => navigate({ page: "box", id: route.id, tab })}
                onBack={() => navigate({ page: "boxes" })}
              />
            ))}

          {/* Box detail */}
          {route.page === "box" && activeBox && (
              <BoxDetailPage
                key={activeBox.id}
                box={withMachine(activeBox)}
                tab={route.tab}
                onTab={(tab) => navigate({ page: "box", id: route.id, tab })}
                previewListen={session?.preview_listen}
                canWrite={session?.token?.scopes.some((s) => s === "admin" || s === "boxes:write") ?? true}
                onBack={() => navigate({ page: "boxes" })}
                onOpenConsole={(opts) => setConsoleState({ open: true, ...opts })}
                onOpenPrompt={() => setPromptOpen(true)}
                onOpenGit={() => navigate({ page: "git", id: activeBox.id })}
                onOpenEnvironment={(id) => navigate({ page: "environment", id, tab: "settings" })}
                onOpenFork={() => setOverlay({ kind: "fork", box: activeBox })}
                onOpenDelete={() => setOverlay({ kind: "delete", box: activeBox })}
                onOpenSaveSnapshot={() => setOverlay({ kind: "saveSnapshot", box: activeBox })}
                onOpenCreateKey={() => {
                  setOverlay({ kind: "createKey", box: activeBox.id });
                }}
                onOpenFiles={() => navigate({ page: "files", id: activeBox.id })}
                onOpenExec={() => setOverlay({ kind: "exec", box: activeBox })}
                onOpenResize={() => setOverlay({ kind: "resize", box: activeBox })}
                onOpenAddDesktop={() => setOverlay({ kind: "addDesktop", box: activeBox })}
                onOpenMove={() => setOverlay({ kind: "move", box: activeBox })}
                onWake={() => handleWake(activeBox)}
                onSleep={() => handleSleep(activeBox)}
                onNewThread={(agent) => handleNewThread(activeBox, agent)}
                onNotify={notify}
                onRefresh={() => void loadFleet()}
                keyRefreshSeq={keyRefreshSeq}
              />
          )}

          {/* Git sub-page */}
          {route.page === "git" && activeBox && (
            <GitView
              key={activeBox.id}
              box={activeBox}
              wt={route.wt}
              onWorktree={(wt) => navigate({ page: "git", id: activeBox.id, wt })}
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

          {route.page === "machines" && (
            <MachinesPage
              tab={route.tab}
              onTab={(tab) => navigate({ page: "machines", tab })}
              loaded={fleetLoaded}
              workers={workers}
              boxes={boxes}
              canLogs={session ? ((session.token?.scopes.includes("admin") ?? false) && !session.token?.environment) : (shellHint?.canLogs ?? false)}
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
              onNavigate={navigate}
              onOpenOperation={(id) =>
                void api.getOperation(id).then(
                  (op) => runStreamingOp(`${op.kind} ${op.box ?? ""}`, op.environment ?? "", op),
                  (e: unknown) => notify(errText(e)),
                )
              }
              onLeadMoved={() => {
                void api.getSession().then(setSession, () => setSession(null));
                void api.health().then((h) => setVersion(h.version), () => {});
                setEventsSeq((n) => n + 1);
                setEnvironmentRefreshSeq((n) => n + 1);
                void loadFleet();
              }}
              onNotify={notify}
            />
          )}

          {route.page === "environments" && (
            <EnvironmentsPage
              loaded={fleetLoaded}
              environments={environments}
              operations={operations}
              onAddEnvironment={() => setOverlay({ kind: "addEnvironment" })}
              onOpenEnvironment={(pid) => navigate({ page: "environment", id: pid })}
              onNewBoxForEnvironment={(pid) => {
                setOverlay({ kind: "createBox", environment: pid });
              }}
              onPublish={(e) => void runInBackground("Publishing template", e.slug, environmentURL(e.id, "/template-publish"), {})}
              onChanged={() => void loadFleet()}
            />
          )}

          {route.page === "snapshots" && (
            <SnapshotsPage
              loaded={fleetLoaded}
              environments={environments}
              load={snapshots}
              onNewBox={(snapshot) => setOverlay({ kind: "createBox", snapshot })}
              onNotify={notify}
            />
          )}

          {route.page === "environment" && (
            <EnvironmentDetailPage
              key={route.id}
              environmentId={route.id}
              tab={route.tab}
              onTab={(tab) => navigate({ page: "environment", id: route.id, tab })}
              onSlugChanged={(slug) => navigate({ page: "environment", id: slug, tab: "settings" })}
              refreshSeq={environmentRefreshSeq}
              snapshots={snapshots}
              operations={operations}
              onFollowOperation={(title, subtitle, op) =>
                // A template box is booted for its shell.
                runStreamingOp(title, subtitle, op, {}, {
                  onDone: (ev) => op.kind === "template_box" && ev.box && void openBoxWithShell(ev.box),
                })
              }
              onBack={() => navigate({ page: "environments" })}
              onOpenBox={(boxId) => navigate({ page: "box", id: boxId })}
              onOpenBoxConsole={(box) => void openBoxWithShell(box)}
              onNewBoxForEnvironment={(pid) => {
                setOverlay({ kind: "createBox", environment: pid });
              }}
              onNewBoxFromSnapshot={(snapshot) => setOverlay({ kind: "createBox", snapshot })}
              onRunInBackground={(title, subtitle, endpoint, body) => void runInBackground(title, subtitle, endpoint, body)}
              onRunOperation={(title, subtitle, endpoint, body, opts) => {
                runStreamingOp(title, subtitle, endpoint, body, opts);
              }}
              onDeleted={() => {
                void loadFleet();
                if (parseLocation(window.location).route.page === "environment") navigate({ page: "environments" });
              }}
              onEnvironmentChanged={() => void loadFleet()}
              onNotify={notify}
            />
          )}

          {route.page === "access" && (
            <AccessPage
              keysSeq={keyRefreshSeq}
              tailscale={session?.auth_method === "tailscale" ? session.tailscale : undefined}
              onCreateKey={() => {
                setOverlay({ kind: "createKey" });
              }}
              onSignedOut={async (notice) => {
                if (await recheckSignIn()) {
                  if (notice) notify(notice, 15_000);
                } else {
                  setSignedOutNotice(notice);
                }
              }}
              onNotify={notify}
            />
          )}

          {route.page === "agents" && (
            <AgentsPage
              onNotify={notify}
              tab={agentsTab}
              onTabChange={(tab) => {
                if (tab !== "config") setAgentsTab(tab);
                navigate({ page: tab === "config" ? "user-layer" : "agents" });
              }}
            />
          )}
          {route.page === "user-layer" && (
            <UserLayerPage
              onTabChange={(tab) => {
                if (tab !== "config") setAgentsTab(tab);
                navigate({ page: tab === "config" ? "user-layer" : "agents" });
              }}
            />
          )}
          {route.page === "mcp-callback" && (
            <div role="status" className="flex items-center gap-2.5 text-ui-body text-ink-2">
              <Spinner className="text-accent" />
              Finishing the MCP sign-in...
            </div>
          )}
          {route.page === "webhooks" && <WebhooksPage onNotify={notify} />}

          {route.page === "events" && (
            <EventsPage
              events={eventLog}
              live={sseLive}
              paused={eventsPaused}
              onTogglePause={() => setEventsPaused((p) => !p)}
            />
          )}

          {route.page === "config" && (
            <ConfigPage
              onNotify={notify}
              onOpenEnvironment={(id) => navigate(id ? { page: "environment", id, tab: "setup" } : { page: "environments" })}
            />
          )}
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
            initialThread={consoleState.thread}
            canSerial={session?.token?.scopes.includes("admin") ?? false}
            onClose={() => setConsoleState({ open: false })}
            onWake={() => handleWake(consoleBox)}
            onNewThread={(agent, size) => handleNewThread(consoleBox, agent, size)}
            onDeleteThread={async (n) => {
              applyBoxes({ type: "thread_removed", id: consoleBox.id, n });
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
          theme={theme}
          onClose={() => {
            if (activeOp.running) activeOp.onDetach?.();
            setActiveOp(null);
          }}
          onOpenBoxConsole={(b) => void openBoxWithShell(b)}
        />
      )}

      {overlay?.kind === "addEnvironment" && (
        <AddEnvironmentModal
          environments={environments}
          onClose={close}
          onStartCreate={async ({ secret, ...req }) => {
            const build = req.mode === "publish" ? "template-publish" : "template-box";
            let id = "";
            // A secret needs the environment to exist, and to be there for its first build.
            if (secret || req.mode === "register") {
              const { environment } = await api.createEnvironment({ ...req, mode: "register" });
              id = environment.id;
              let failed = "";
              if (secret) {
                await api.upsertEnvironmentSecret({ environment: id, ...secret }).catch((e: unknown) => {
                  failed = `, but its secret wasn't saved, so nothing was built: ${errText(e)}`;
                });
              }
              if (failed || req.mode === "register") {
                close();
                await loadFleet();
                notify(`Added ${environment.slug}${failed || (environment.github_note ? `: ${environment.github_note}` : "")}`);
                navigate({ page: "environment", id });
                return;
              }
            }
            close();
            // The size and image are in its recipe by now, if it's registered.
            const { ref, refs } = req;
            void runInBackground(
              `Adding ${req.slug ?? "the environment"}`,
              req.mode === "publish" ? "Builds and publishes its template" : "Boots its template box",
              id ? environmentURL(id, `/${build}`) : "/v1/environments",
              id ? { ref, refs } : { ...createEnvironmentBody(req) },
              (ev) => {
                const made = id || ev.environment?.id;
                return made ? { label: "Open", onPress: () => navigate({ page: "environment", id: made }) } : undefined;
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
          key={overlayKey}
          environments={environments}
          boxes={boxes}
          workers={workers}
          initialEnvironment={overlay.environment}
          initialSnapshot={overlay.snapshot}
          onClose={close}
          onCreatedMany={(all) => {
            const made = all.flatMap((one) => (one.box ? [one.box] : []));
            addBoxes(made);
            const bad = all.flatMap((one) => {
              const why = one.error ?? (one.thread_error && `terminal failed: ${one.thread_error}`);
              return why ? [`${one.name}: ${why}`] : [];
            });
            return { text: [`Created ${made.length} of ${all.length} boxes`, ...bad].join(". "), action: { label: "Open", onPress: () => navigate({ page: "boxes" }) } };
          }}
          onCreated={(box) => {
            const without = withheldSummary(box.withheld);
            const made = box.thread_error
              ? `Created ${box.id}, but its terminal failed: ${box.thread_error}`
              : box.thread
                ? `Created ${box.id} with ${box.thread.agent || "a command"} in #${box.thread.n}`
                : `Created ${box.id}`;
            return madeBox(without ? `${made}. Not granted to its environment: ${without}` : made, box, box.thread?.n);
          }}
        />
      )}

      {overlay?.kind === "runOnce" && <RunOnceModal onClose={close} />}

      {overlay?.kind === "fork" && (
        <ForkModal
          key={overlayKey}
          box={overlay.box}
          onClose={close}
          onForked={(forked) => madeBox(`Forked ${overlay.box.id} → ${forked.id}`, forked)}
        />
      )}

      {overlay?.kind === "saveSnapshot" && (
        <SaveSnapshotModal
          key={overlayKey}
          box={overlay.box}
          onClose={close}
          onSaved={(s) => {
            setEnvironmentRefreshSeq((n) => n + 1);
            return { text: `Saved snapshot ${s.name}` };
          }}
        />
      )}

      {overlay?.kind === "delete" && (
        <DeleteBoxModal
          key={overlayKey}
          box={overlay.box}
          onClose={close}
          onDeleted={() => {
            const id = overlay.box.id;
            setBoxes((prev) => prev.filter((b) => b.id !== id));
            const now = parseLocation(window.location).route;
            if ("id" in now && now.id === id) navigate({ page: "boxes" });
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
            void runInBackground(`Resizing ${overlay.box.id}`, `POST /v1/boxes/${overlay.box.id}/resize`, `/v1/boxes/${encodeURIComponent(overlay.box.id)}/resize`, body)
          }
        />
      )}
      {overlay?.kind === "addDesktop" && (
        <AddDesktopModal
          box={overlay.box}
          onClose={close}
          onSubmit={() =>
            void runInBackground(
              `Adding a desktop to ${overlay.box.id}`,
              `POST /v1/boxes/${overlay.box.id}/desktop/install`,
              `/v1/boxes/${encodeURIComponent(overlay.box.id)}/desktop/install?wake=1`,
              {},
              ({ box }) => box && { label: "Open desktop", onPress: () => void openDesktop(box) },
            )
          }
        />
      )}
      {desktopDialog}
      {overlay?.kind === "move" && (
        <MoveModal
          box={withMachine(overlay.box)}
          workers={workers}
          onClose={close}
          onSubmit={(body) =>
            void runInBackground(`Moving ${overlay.box.id}`, body.to ? `to ${body.to}` : "to any machine with room", `/v1/boxes/${encodeURIComponent(overlay.box.id)}/move`, body)
          }
        />
      )}

      {overlay?.kind === "shortcuts" && <ShortcutsModal onClose={close} />}

      <Toasts />
    </div>
    </Environments.Provider>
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
  right?: React.ReactNode;
  liveDot?: boolean | undefined;
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className={`inset-focus flex h-11 w-full items-center gap-3 rounded-[2px] px-2 text-left text-ui-body transition ${
        active
          ? "bg-surface-3 font-medium text-ink"
          : "text-ink-2 hover:bg-surface-3 hover:text-ink"
      }`}
    >
      <span className={active ? "text-ink" : "text-ink-2"}>{icon}</span>
      <span className="truncate">{label}</span>
      {right && <span className="ml-auto font-mono text-ui-meta text-ink-3">{right}</span>}
      {liveDot !== undefined && (
        <span className={`ml-auto h-2 w-2 rounded-full ${liveDot ? "bg-ok-dot" : "bg-ink-3"}`} />
      )}
    </button>
  );
}
