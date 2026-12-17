import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  AgentIcon,
  PixelClose as X,
  PixelCollapse as Minimize2,
  PixelExpand as Maximize2,
  PixelKeyboard as Keyboard,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelSend as Send,
  PixelTerminal as TerminalIcon,
} from "./PixelIcons";
import { api, type Box, type Thread, errText } from "../lib/api";
import { useProfileAgents } from "../lib/hooks";
import { Spinner } from "./Loading";

interface ConsoleDrawerProps {
  box: Box;
  theme: "light" | "dark";
  initialThread?: number | undefined;
  /** The token may open the serial console (admin); adds a pinned Serial tab. */
  canSerial?: boolean | undefined;
  onClose: () => void;
  onWake: () => Promise<void>;
  onNewThread: (agent?: string, size?: { rows: number; cols: number }) => Promise<Thread | null>;
  onDeleteThread?: ((n: number) => Promise<void>) | undefined;
}

const AGENT_LABELS: Record<string, string> = {
  claude: "Claude",
  codex: "Codex",
  opencode: "OpenCode",
};

export function agentLabel(name: string): string {
  return AGENT_LABELS[name] ?? name.charAt(0).toUpperCase() + name.slice(1);
}

type PaneStatus = "connecting" | "connected" | "closed" | "error";

interface PaneState {
  status: PaneStatus;
  msg: string;
  cols: number;
  rows: number;
}

interface XtermBundle {
  Terminal: typeof import("@xterm/xterm").Terminal;
  FitAddon: typeof import("@xterm/addon-fit").FitAddon;
  WebLinksAddon: typeof import("@xterm/addon-web-links").WebLinksAddon;
}

let xtermPromise: Promise<XtermBundle> | null = null;
function loadXterm(): Promise<XtermBundle> {
  if (!xtermPromise) {
    xtermPromise = Promise.all([
      import("@xterm/xterm"),
      import("@xterm/addon-fit"),
      import("@xterm/addon-web-links"),
      import("@xterm/xterm/css/xterm.css"),
    ]).then(([x, fit, links]) => ({
      Terminal: x.Terminal,
      FitAddon: fit.FitAddon,
      WebLinksAddon: links.WebLinksAddon,
    }));
  }
  return xtermPromise;
}

const TOUCH_KEYS: Array<{ label: string; seq: string }> = [
  { label: "Esc", seq: "\x1b" },
  { label: "Tab", seq: "\t" },
  { label: "^C", seq: "\x03" },
  { label: "^D", seq: "\x04" },
  { label: "↑", seq: "\x1b[A" },
  { label: "↓", seq: "\x1b[B" },
  { label: "←", seq: "\x1b[D" },
  { label: "→", seq: "\x1b[C" },
  { label: "Enter", seq: "\r" },
];

const XTERM_THEME_DARK = {
  background: "#000000",
  foreground: "#f2f2f2",
  cursor: "#5a7bff",
  cursorAccent: "#000000",
  selectionBackground: "#3553d166",
  black: "#000000",
  red: "#ff6b6b",
  green: "#4cc26a",
  yellow: "#e3b341",
  blue: "#5a7bff",
  magenta: "#c792ea",
  cyan: "#73daca",
  white: "#f2f2f2",
  brightBlack: "#5c5c5c",
  brightRed: "#ff8787",
  brightGreen: "#69db7c",
  brightYellow: "#ffd43b",
  brightBlue: "#748ffc",
  brightMagenta: "#da77f2",
  brightCyan: "#66d9e8",
  brightWhite: "#ffffff",
};

const XTERM_THEME_LIGHT = {
  background: "#ffffff",
  foreground: "#000000",
  cursor: "#2d4fe0",
  cursorAccent: "#ffffff",
  selectionBackground: "#2d4fe033",
  black: "#000000",
  red: "#c4222d",
  green: "#1a7f37",
  yellow: "#8a5a00",
  blue: "#2d4fe0",
  magenta: "#8250df",
  cyan: "#0e7490",
  white: "#e5e5e5",
  brightBlack: "#737373",
  brightRed: "#dc2626",
  brightGreen: "#16a34a",
  brightYellow: "#a16207",
  brightBlue: "#1d4ed8",
  brightMagenta: "#7c3aed",
  brightCyan: "#0891b2",
  brightWhite: "#ffffff",
};

interface TerminalPaneProps {
  boxId: string;
  thread: number;
  /** "serial" attaches to the VM's serial console instead of a thread. */
  mode?: "thread" | "serial" | undefined;
  theme: "light" | "dark";
  active: boolean;
  fullscreen: boolean;
  reconnectSeq: number;
  /** An agent whose process exited: start it again in its session before attaching. */
  resumeFirst?: boolean | undefined;
  onCloseDrawer: () => void;
  onToggleFullscreen: () => void;
  onStateChange: (state: PaneState) => void;
  onRegisterSender: (send: ((seq: string) => void) | null) => void;
}

function TerminalPane({
  boxId,
  thread,
  mode = "thread",
  theme,
  active,
  fullscreen,
  reconnectSeq,
  resumeFirst = false,
  onCloseDrawer,
  onToggleFullscreen,
  onStateChange,
  onRegisterSender,
}: TerminalPaneProps) {
  const containerRef = useRef<HTMLDivElement>(null);
  const termRef = useRef<import("@xterm/xterm").Terminal | null>(null);
  const fitRef = useRef<import("@xterm/addon-fit").FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const encoderRef = useRef(new TextEncoder());
  const lastSizeRef = useRef<{ cols: number; rows: number }>({ cols: 0, rows: 0 });
  const activeRef = useRef(active);
  activeRef.current = active;
  const themeRef = useRef(theme);
  themeRef.current = theme;
  const resumeRef = useRef(resumeFirst);
  resumeRef.current = resumeFirst;

  const onCloseRef = useRef(onCloseDrawer);
  onCloseRef.current = onCloseDrawer;
  const onFullscreenRef = useRef(onToggleFullscreen);
  onFullscreenRef.current = onToggleFullscreen;
  const onStateRef = useRef(onStateChange);
  onStateRef.current = onStateChange;
  const onRegisterSenderRef = useRef(onRegisterSender);
  onRegisterSenderRef.current = onRegisterSender;

  const [localError, setLocalError] = useState<string | null>(null);
  const [localReconnect, setLocalReconnect] = useState(0);

  const reportState = useCallback((status: PaneStatus, msg = "", cols?: number, rows?: number) => {
    const c = cols ?? (lastSizeRef.current.cols || 80);
    const r = rows ?? (lastSizeRef.current.rows || 24);
    onStateRef.current({ status, msg, cols: c, rows: r });
  }, []);

  const sendVisibility = useCallback((visible: boolean) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(JSON.stringify({ type: "visibility", visible }));
    }
  }, []);

  // Mount xterm + WebSocket once per pane (and only reconnect on explicit reconnectSeq).
  useEffect(() => {
    let disposed = false;
    let term: import("@xterm/xterm").Terminal | null = null;
    let fit: import("@xterm/addon-fit").FitAddon | null = null;
    let ws: WebSocket | null = null;
    let resizeObs: ResizeObserver | null = null;
    let rafId = 0;
    let connectTimer: number | null = null;
    let cleanupVis: (() => void) | undefined;
    let readyReceived = false;
    const container = containerRef.current;
    // Read through a function: TS narrows `disposed` to false after the check in start
    // and does not see the cleanup's write across the awaits below.
    const isDisposed = () => disposed;

    setLocalError(null);
    reportState("connecting", "");

    const start = async () => {
      let bundle: XtermBundle;
      try {
        bundle = await loadXterm();
      } catch (err) {
        if (!disposed) {
          const msg = errText(err, "Failed to load terminal");
          setLocalError(msg);
          reportState("error", msg);
        }
        return;
      }
      if (disposed || !containerRef.current) return;

      term = new bundle.Terminal({
        fontSize: window.innerWidth <= 860 ? 12 : 13.5,
        fontFamily: '"JetBrains Mono", "Adwaita Mono", ui-monospace, SFMono-Regular, Menlo, monospace',
        lineHeight: 1.2,
        cursorBlink: true,
        cursorStyle: "block",
        scrollback: 5000,
        convertEol: false,
        allowProposedApi: false,
        theme: themeRef.current === "light" ? XTERM_THEME_LIGHT : XTERM_THEME_DARK,
      });
      fit = new bundle.FitAddon();
      term.loadAddon(fit);
      term.loadAddon(new bundle.WebLinksAddon());

      // Keyboard shortcuts owned by the Console drawer:
      // - Ctrl+] detaches & closes drawer
      // - Alt+Enter toggles fullscreen
      // - Ctrl+Shift+C copies selection; Ctrl+Shift+V lets browser paste
      term.attachCustomKeyEventHandler((ev: KeyboardEvent) => {
        if (ev.type !== "keydown") return true;
        if (ev.ctrlKey && ev.key === "]") {
          ev.preventDefault();
          onCloseRef.current();
          return false;
        }
        if (ev.altKey && ev.key === "Enter") {
          ev.preventDefault();
          onFullscreenRef.current();
          return false;
        }
        if (ev.ctrlKey && ev.shiftKey && (ev.key === "C" || ev.key === "c")) {
          const sel = term?.getSelection();
          if (sel) {
            void navigator.clipboard.writeText(sel);
            return false;
          }
        }
        if (ev.ctrlKey && ev.shiftKey && (ev.key === "V" || ev.key === "v")) {
          return false;
        }
        return true;
      });

      containerRef.current.replaceChildren();
      term.open(containerRef.current);
      fit.fit();

      termRef.current = term;
      fitRef.current = fit;

      const cols = Math.max(20, term.cols || 80);
      const rows = Math.max(6, term.rows || 24);
      lastSizeRef.current = { cols, rows };
      reportState("connecting", "", cols, rows);

      if (mode === "thread" && resumeRef.current) {
        term.write("\x1b[90mResuming the agent's session...\x1b[0m\r\n");
        try {
          await api.resumeThread(boxId, thread);
        } catch (err) {
          if (isDisposed()) return;
          const msg = errText(err, "Failed to resume");
          setLocalError(msg);
          reportState("error", msg);
          return;
        }
        if (isDisposed()) return;
      }
      const url =
        mode === "serial"
          ? api.serialWSURL(boxId, { rows, cols })
          : api.attachWSURL(boxId, { thread, rows, cols });
      ws = new WebSocket(url);
      ws.binaryType = "arraybuffer";
      wsRef.current = ws;

      const sendBinary = (data: string) => {
        if (ws && ws.readyState === WebSocket.OPEN) {
          ws.send(encoderRef.current.encode(data));
        }
      };

      const sendResizeIfChanged = (c: number, r: number) => {
        if (c <= 0 || r <= 0) return;
        if (lastSizeRef.current.cols === c && lastSizeRef.current.rows === r) return;
        lastSizeRef.current = { cols: c, rows: r };
        reportState(readyReceived ? "connected" : "connecting", "", c, r);
        if (ws && ws.readyState === WebSocket.OPEN && activeRef.current) {
          ws.send(JSON.stringify({ type: "resize", rows: r, cols: c }));
        }
      };

      if (activeRef.current) {
        onRegisterSenderRef.current(sendBinary);
      }

      term.onData((data) => {
        if (data === "\x1d") {
          onCloseRef.current();
          return;
        }
        sendBinary(data);
      });
      term.onResize(({ cols: c, rows: r }) => sendResizeIfChanged(c, r));

      const scheduleFit = () => {
        if (rafId) cancelAnimationFrame(rafId);
        rafId = requestAnimationFrame(() => {
          rafId = 0;
          if (!disposed && activeRef.current && fit && containerRef.current && containerRef.current.clientWidth > 0) {
            try {
              fit.fit();
            } catch {
              // Ignore transient zero-size layout passes.
            }
          }
        });
      };

      resizeObs = new ResizeObserver(scheduleFit);
      resizeObs.observe(containerRef.current);

      const onVis = () => {
        sendVisibility(activeRef.current && document.visibilityState === "visible");
      };
      document.addEventListener("visibilitychange", onVis);
      cleanupVis = () => document.removeEventListener("visibilitychange", onVis);

      // Watchdog: never hang silently on "connecting" forever.
      connectTimer = window.setTimeout(() => {
        if (!disposed && !readyReceived) {
          const msg = "Timed out waiting for terminal";
          setLocalError(msg);
          reportState("error", msg);
          ws?.close();
        }
      }, 10000);

      ws.onopen = () => {
        if (disposed) return;
        sendVisibility(activeRef.current && document.visibilityState === "visible");
      };

      ws.onmessage = (ev) => {
        if (disposed || !term) return;
        if (ev.data instanceof ArrayBuffer) {
          if (!readyReceived) {
            readyReceived = true;
            if (connectTimer !== null) {
              window.clearTimeout(connectTimer);
              connectTimer = null;
            }
            reportState("connected", "");
          }
          term.write(new Uint8Array(ev.data));
          return;
        }
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data) as { type: string; exit_code?: number | undefined; error?: string | undefined };
            if (msg.type === "ready") {
              readyReceived = true;
              if (connectTimer !== null) {
                window.clearTimeout(connectTimer);
                connectTimer = null;
              }
              setLocalError(null);
              reportState("connected", "");
              if (activeRef.current) {
                scheduleFit();
                term.focus();
              }
            } else if (msg.type === "exit") {
              term.write(`\r\n\x1b[90m[exited ${msg.exit_code ?? 0}]\x1b[0m\r\n`);
              reportState("closed", `Exited (${msg.exit_code ?? 0})`);
            } else if (msg.type === "error") {
              if (connectTimer !== null) {
                window.clearTimeout(connectTimer);
                connectTimer = null;
              }
              const errText = msg.error || "Terminal error";
              setLocalError(errText);
              reportState("error", errText);
            }
          } catch {
            term.write(ev.data);
          }
        }
      };

      ws.onerror = () => {
        if (disposed) return;
        if (connectTimer !== null) {
          window.clearTimeout(connectTimer);
          connectTimer = null;
        }
        setLocalError((prev) => prev ?? "WebSocket connection failed");
        reportState("error", "WebSocket connection failed");
      };

      ws.onclose = () => {
        if (disposed) return;
        if (connectTimer !== null) {
          window.clearTimeout(connectTimer);
          connectTimer = null;
        }
        if (!readyReceived) {
          setLocalError((prev) => prev ?? "Connection closed");
          reportState("error", "Connection closed");
        } else {
          reportState("closed", "Disconnected");
        }
      };
    };

    void start();

    return () => {
      disposed = true;
      if (connectTimer !== null) window.clearTimeout(connectTimer);
      if (rafId) cancelAnimationFrame(rafId);
      cleanupVis?.();
      resizeObs?.disconnect();
      if (activeRef.current) onRegisterSenderRef.current(null);
      ws?.close();
      wsRef.current = null;
      fitRef.current = null;
      termRef.current = null;
      term?.dispose();
      container?.replaceChildren();
    };
  }, [boxId, thread, mode, reconnectSeq, localReconnect, reportState, sendVisibility]);

  // Update xterm theme live when Light/Dark changes without reconnecting.
  useEffect(() => {
    if (termRef.current) {
      termRef.current.options.theme = theme === "light" ? XTERM_THEME_LIGHT : XTERM_THEME_DARK;
    }
  }, [theme]);

  // Sync active tab visibility, focus, and fit instantaneously (0ms tab switch).
  useEffect(() => {
    sendVisibility(active && document.visibilityState === "visible");
    if (!active) return;
    onRegisterSenderRef.current((data: string) => {
      const ws = wsRef.current;
      if (ws && ws.readyState === WebSocket.OPEN) {
        ws.send(encoderRef.current.encode(data));
      }
    });
    const raf = requestAnimationFrame(() => {
      if (fitRef.current && containerRef.current && containerRef.current.clientWidth > 0) {
        try {
          fitRef.current.fit();
        } catch {
          // Ignore transient fit failure.
        }
      }
      termRef.current?.focus();
    });
    return () => cancelAnimationFrame(raf);
  }, [active, fullscreen, sendVisibility]);

  return (
    <div className={`relative min-h-0 flex-1 overflow-hidden bg-bg ${active ? "flex flex-col" : "hidden"}`}>
      <div className="min-h-0 flex-1 overflow-hidden px-3 py-2.5">
        <div ref={containerRef} className="h-full w-full" />
      </div>
      {localError && (
        <div className="absolute inset-0 flex items-center justify-center bg-[var(--scrim)] p-6">
          <div className="w-full max-w-sm rounded-[2px] border border-line-2 bg-bg p-5 text-center">
            <div className="text-[12.5px] font-medium text-err">Terminal error</div>
            <p className="mt-1.5 font-mono text-[11.5px] text-ink-2 break-words">{localError}</p>
            <button
              type="button"
              onClick={() => setLocalReconnect((n) => n + 1)}
              className="mt-4 inline-flex h-8.5 items-center gap-1.5 rounded-[2px] bg-cta px-3.5 text-[12px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              <RefreshCw className="h-5 w-5" />
              Reconnect
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

// The serial console's tab key among thread numbers.
const SERIAL = -1;

function isTarget(n: number | null): n is number {
  return n !== null && (n > 0 || n === SERIAL);
}

export function ConsoleDrawer({
  box,
  theme,
  initialThread,
  canSerial = false,
  onClose,
  onWake,
  onNewThread,
  onDeleteThread,
}: ConsoleDrawerProps) {
  // What its credential profile is signed in to.
  const availableAgents = useProfileAgents(box.profile);
  const threads = useMemo(() => box.threads ?? [], [box.threads]);
  const isRunning = box.state === "running";

  const [selectedThread, setSelectedThread] = useState<number | null>(() => {
    if (initialThread && initialThread > 0) return initialThread;
    return threads[0]?.n ?? null;
  });

  // Track which thread tabs have been opened in this drawer session so switching
  // between them stays mounted (0ms instant switch) without eagerly connecting
  // every background thread on open.
  const [openedThreads, setOpenedThreads] = useState<number[]>(() => {
    if (initialThread && initialThread > 0) return [initialThread];
    return threads[0] ? [threads[0].n] : [];
  });

  const [fullscreen, setFullscreen] = useState(() => window.innerWidth <= 860);
  const [showKeyBar, setShowKeyBar] = useState(() => window.innerWidth <= 860);
  const [reconnectMap, setReconnectMap] = useState<Record<string, number>>({});
  const [paneStates, setPaneStates] = useState<Record<string, PaneState>>({});
  const [quickInput, setQuickInput] = useState("");
  const [cachedConsole, setCachedConsole] = useState("");
  const [waking, setWaking] = useState(false);
  const [creating, setCreating] = useState<string | null>(null);
  const [closingThread, setClosingThread] = useState<number | null>(null);
  const [newMenuOpen, setNewMenuOpen] = useState(false);

  const activeSenderRef = useRef<((seq: string) => void) | null>(null);
  const drawerRef = useRef<HTMLDivElement>(null);
  const newMenuRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (!newMenuOpen) return;
    const onPointerDown = (e: MouseEvent) => {
      if (newMenuRef.current && !newMenuRef.current.contains(e.target as Node)) {
        setNewMenuOpen(false);
      }
    };
    window.addEventListener("mousedown", onPointerDown);
    return () => window.removeEventListener("mousedown", onPointerDown);
  }, [newMenuOpen]);

  const activeKey = selectedThread ? String(selectedThread) : "";
  const activeState: PaneState = paneStates[activeKey] ?? {
    status: activeKey ? "connecting" : "closed",
    msg: "",
    cols: 120,
    rows: 36,
  };

  // Prune openedThreads if a thread disappears from box.threads (e.g. exited shell).
  const liveThreadSet = useMemo(() => new Set(threads.map((t) => t.n)), [threads]);
  useEffect(() => {
    setOpenedThreads((prev) => {
      const next = prev.filter((n) => n === SERIAL || liveThreadSet.has(n));
      return next.length === prev.length ? prev : next;
    });
    if (selectedThread !== null && selectedThread !== SERIAL && !liveThreadSet.has(selectedThread)) {
      setSelectedThread(threads[0]?.n ?? null);
    }
  }, [liveThreadSet, selectedThread, threads]);

  // Ensure selected thread is in openedThreads.
  useEffect(() => {
    if (isTarget(selectedThread)) {
      setOpenedThreads((prev) => (prev.includes(selectedThread) ? prev : [...prev, selectedThread]));
    }
  }, [selectedThread]);

  // Load cached console output for asleep boxes without waking them.
  useEffect(() => {
    if (isRunning) return;
    let cancelled = false;
    void api
      .consoleBox(box.id)
      .then((res) => {
        if (!cancelled) setCachedConsole(res.console);
      })
      .catch(() => {
        if (!cancelled) setCachedConsole("");
      });
    return () => {
      cancelled = true;
    };
  }, [box.id, isRunning]);

  // Window-level shortcuts when focus is outside xterm.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.ctrlKey && e.key === "]") {
        e.preventDefault();
        e.stopPropagation();
        onClose();
        return;
      }
      if (e.altKey && e.key === "Enter") {
        e.preventDefault();
        setFullscreen((f) => !f);
        return;
      }
      if (e.key === "Escape") {
        if (newMenuOpen) {
          e.preventDefault();
          setNewMenuOpen(false);
          return;
        }
        const inXterm = document.activeElement?.closest(".xterm") !== null;
        if (!inXterm) {
          e.preventDefault();
          onClose();
        }
      }
    };
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, [onClose, newMenuOpen]);

  const handleWakeAttach = async () => {
    setWaking(true);
    try {
      await onWake();
    } finally {
      setWaking(false);
    }
  };

  const handleCreate = async (agent?: string) => {
    if (creating) return;
    setCreating(agent || "shell");
    try {
      const size = {
        rows: activeState.rows > 0 ? activeState.rows : 36,
        cols: activeState.cols > 0 ? activeState.cols : 120,
      };
      const th = await onNewThread(agent, size);
      if (th) {
        setOpenedThreads((prev) => (prev.includes(th.n) ? prev : [...prev, th.n]));
        setSelectedThread(th.n);
      }
    } finally {
      setCreating(null);
    }
  };

  const handleCloseThread = async (n: number) => {
    if (closingThread !== null) return;
    setClosingThread(n);
    try {
      setOpenedThreads((prev) => prev.filter((id) => id !== n));
      if (selectedThread === n) {
        const remaining = threads.filter((t) => t.n !== n);
        setSelectedThread(remaining[0]?.n ?? null);
      }
      if (onDeleteThread) {
        await onDeleteThread(n);
      } else {
        await api.deleteThread(box.id, n);
      }
    } finally {
      setClosingThread(null);
    }
  };

  const handleQuickSend = (e: React.SubmitEvent<HTMLFormElement>) => {
    e.preventDefault();
    if (!quickInput) return;
    activeSenderRef.current?.(quickInput + "\r");
    setQuickInput("");
  };

  const hasTarget = isTarget(selectedThread);
  const serialActive = selectedThread === SERIAL;

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end bg-[var(--scrim)]"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        ref={drawerRef}
        className={`flex h-full flex-col border-l border-line bg-bg text-ink transition-[width] duration-150 ${
          fullscreen ? "w-full border-l-0" : "w-full md:w-[min(1140px,84vw)]"
        }`}
      >
        {/* Single-row 44px architectural terminal tab bar */}
        <div className="flex h-11 shrink-0 items-stretch border-b border-line bg-bg">
          {/* Box identity */}
          <div className="flex shrink-0 items-center gap-2 border-r border-line px-3.5">
            <span
              className={`h-2 w-2 shrink-0 rounded-full ${
                isRunning
                  ? activeState.status === "connected"
                    ? "bg-ok-dot"
                    : activeState.status === "error"
                      ? "bg-err"
                      : activeState.status === "connecting"
                        ? "bg-warn-dot"
                        : "bg-ink-3"
                  : "bg-sleep"
              }`}
            />
            <span className="font-mono text-[12.5px] font-medium text-ink">{box.id}</span>
          </div>

          {/* Horizontal scrollable flush tabs */}
          <div className="flex min-w-0 flex-1 items-stretch overflow-x-auto">
            {threads.map((th: Thread) => {
              const active = selectedThread === th.n;
              const label = th.title || th.agent || "thread";
              // A thread started in a worktree says which.
              const where = th.dir?.match(/\/\.hutch\/worktrees\/([^/]+)$/)?.[1];
              const isClosing = closingThread === th.n;
              return (
                <div
                  key={th.n}
                  role="tab"
                  aria-selected={active}
                  title={`#${th.n} ${label}${where ? ` in worktree ${where}` : ""} (middle-click to close)`}
                  onClick={() => setSelectedThread(th.n)}
                  onAuxClick={(e) => {
                    if (e.button === 1) {
                      e.preventDefault();
                      void handleCloseThread(th.n);
                    }
                  }}
                  className={`group relative flex shrink-0 cursor-pointer items-center gap-1.5 border-r border-line pr-1.5 pl-3 font-mono text-[12px] transition ${
                    active
                      ? "bg-accent-bg text-ink after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-accent"
                      : "text-ink-2 hover:bg-surface-2 hover:text-ink"
                  } ${isClosing ? "opacity-45" : ""}`}
                >
                  <span className={active ? "text-accent-ink" : "text-ink-3"}>#{th.n}</span>
                  <span className="max-w-[150px] truncate">{label}</span>
                  {where && <span className="max-w-[90px] truncate text-[11px] text-ink-3">@{where}</span>}
                  {th.unread && <span className="h-1.5 w-1.5 shrink-0 rounded-full bg-accent" />}
                  <button
                    type="button"
                    disabled={isClosing}
                    title={`Close thread #${th.n}`}
                    aria-label={`Close thread #${th.n}`}
                    onClick={(e) => {
                      e.stopPropagation();
                      void handleCloseThread(th.n);
                    }}
                    className={`ml-0.5 inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-[2px] transition ${
                      active
                        ? "text-ink-2 hover:bg-err-bg hover:text-err"
                        : "text-ink-3 opacity-60 group-hover:opacity-100 hover:bg-err-bg hover:text-err"
                    }`}
                  >
                    <X className="h-5 w-5" />
                  </button>
                </div>
              );
            })}
          </div>

          {/* Serial console: pinned, admin only, never wakes the box */}
          {canSerial && (
            <div
              role="tab"
              aria-selected={serialActive}
              aria-disabled={!isRunning}
              title={
                isRunning
                  ? "The VM's serial console: a root shell that works when the guest is broken"
                  : "The serial console needs a running VM; it never wakes the box"
              }
              onClick={() => {
                if (isRunning) setSelectedThread(SERIAL);
              }}
              className={`relative flex shrink-0 items-center gap-1.5 border-l border-line px-3 font-mono text-[12px] transition ${
                !isRunning
                  ? "cursor-not-allowed text-ink-3 opacity-50"
                  : serialActive
                    ? "cursor-pointer bg-accent-bg text-ink after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-accent"
                    : "cursor-pointer text-ink-2 hover:bg-surface-2 hover:text-ink"
              }`}
            >
              <span>serial</span>
              <span className="rounded-[2px] border border-warn px-1 text-[10.5px] leading-4 text-warn">root</span>
            </div>
          )}

          {/* Right-pinned utility controls */}
          <div className="flex shrink-0 items-center gap-0.5 border-l border-line px-1.5">
            {isRunning && (
              <div ref={newMenuRef} className="relative">
                <button
                  type="button"
                  disabled={creating !== null}
                  onClick={() => setNewMenuOpen((v) => !v)}
                  title="New terminal or agent thread"
                  aria-haspopup="menu"
                  aria-expanded={newMenuOpen}
                  className={`inline-flex h-8 w-8 items-center justify-center rounded-[2px] transition disabled:opacity-45 ${
                    newMenuOpen
                      ? "bg-accent-bg text-accent-ink"
                      : "text-ink-2 hover:bg-surface-2 hover:text-ink"
                  }`}
                >
                  <Plus className="h-5 w-5" />
                </button>
                {newMenuOpen && (
                  <div
                    role="menu"
                    className="absolute top-full right-0 z-30 mt-1.5 min-w-[168px] rounded-[2px] border border-line-2 bg-bg py-1 shadow-lg"
                  >
                    <button
                      type="button"
                      role="menuitem"
                      disabled={creating !== null}
                      onClick={() => {
                        setNewMenuOpen(false);
                        void handleCreate();
                      }}
                      className="flex h-9 w-full items-center gap-2.5 px-3 text-left font-mono text-[12px] text-ink hover:bg-surface-2 disabled:opacity-45"
                    >
                      <TerminalIcon className="h-5 w-5 text-ink-2" />
                      <span>Shell</span>
                      <span className="ml-auto text-[11px] text-ink-3">bash</span>
                    </button>
                    {availableAgents.length > 0 && (
                      <>
                        <div className="my-1 border-t border-line" />
                        {availableAgents.map((ag) => (
                          <button
                            key={ag}
                            type="button"
                            role="menuitem"
                            disabled={creating !== null}
                            onClick={() => {
                              setNewMenuOpen(false);
                              void handleCreate(ag);
                            }}
                            className="flex h-9 w-full items-center gap-2.5 px-3 text-left font-mono text-[12px] text-ink hover:bg-surface-2 disabled:opacity-45"
                          >
                            <AgentIcon agent={ag} className="h-5 w-5 text-ink-2" />
                            <span>{agentLabel(ag)}</span>
                          </button>
                        ))}
                      </>
                    )}
                  </div>
                )}
              </div>
            )}
            <button
              type="button"
              onClick={() => setShowKeyBar((v) => !v)}
              title="Toggle touch key bar"
              className={`inline-flex h-8 w-8 items-center justify-center rounded-[2px] transition ${
                showKeyBar
                  ? "bg-accent-bg text-accent-ink"
                  : "text-ink-2 hover:bg-surface-2 hover:text-ink"
              }`}
            >
              <Keyboard className="h-5 w-5" />
            </button>
            {isRunning && activeKey && (
              <button
                type="button"
                onClick={() =>
                  setReconnectMap((prev) => ({ ...prev, [activeKey]: (prev[activeKey] ?? 0) + 1 }))
                }
                title="Reconnect active terminal"
                className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 transition hover:bg-surface-2 hover:text-ink"
              >
                <RefreshCw className="h-5 w-5" />
              </button>
            )}
            <button
              type="button"
              onClick={() => setFullscreen((f) => !f)}
              title="Full screen (Alt+Enter)"
              className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 transition hover:bg-surface-2 hover:text-ink"
            >
              {fullscreen ? <Minimize2 className="h-5 w-5" /> : <Maximize2 className="h-5 w-5" />}
            </button>
            <button
              type="button"
              onClick={onClose}
              title="Detach & close (Ctrl+])"
              className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 transition hover:bg-err-bg hover:text-err"
            >
              <X className="h-5 w-5" />
            </button>
          </div>
        </div>

        {/* Terminal viewport(s) */}
        {!isRunning ? (
          <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-bg">
            <pre className="flex-1 overflow-auto p-5 font-mono text-[11.5px] leading-5 text-ink-3">
              {cachedConsole || "No cached console output."}
            </pre>
            <div className="absolute inset-0 flex items-center justify-center bg-[var(--scrim)] p-6">
              <div className="w-full max-w-sm rounded-[2px] border border-line-2 bg-bg p-5 text-center">
                <div className="mb-1 text-[13px] font-medium text-ink">Box {box.id} is {box.state}</div>
                <p className="mb-4 text-[12px] text-ink-2">
                  Inspecting cached console output does not wake the box. Wake it to attach an interactive terminal.
                </p>
                <button
                  type="button"
                  disabled={waking}
                  onClick={() => void handleWakeAttach()}
                  className="inline-flex h-9 items-center justify-center gap-2 rounded-[2px] bg-cta px-4 text-[12.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-50"
                >
                  {waking ? <Spinner className="text-current" /> : <Play className="h-5 w-5" />}
                  {waking ? "Waking..." : "Wake & attach"}
                </button>
              </div>
            </div>
          </div>
        ) : !hasTarget ? (
          <div className="flex min-h-0 flex-1 items-center justify-center bg-bg p-6">
            <div className="w-full max-w-sm rounded-[2px] border border-line bg-bg p-6 text-center">
              <div className="text-[13px] font-medium text-ink">No open terminals</div>
              <p className="mt-1.5 text-[12px] text-ink-2">
                Start a persistent shell or Claude thread in <span className="font-mono text-ink">{box.id}</span>.
              </p>
              <div className="mt-4 flex flex-wrap items-center justify-center gap-2">
                {availableAgents.map((ag) => (
                  <button
                    key={ag}
                    type="button"
                    disabled={creating !== null}
                    onClick={() => void handleCreate(ag)}
                    className="inline-flex h-9 items-center gap-1.5 rounded-[2px] bg-cta px-3.5 text-[12.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
                  >
                    <AgentIcon agent={ag} className="h-5 w-5" />
                    {agentLabel(ag)}
                  </button>
                ))}
                <button
                  type="button"
                  disabled={creating !== null}
                  onClick={() => void handleCreate()}
                  className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:bg-surface-2 disabled:opacity-45"
                >
                  <TerminalIcon className="h-5 w-5" />
                  Shell
                </button>
              </div>
            </div>
          </div>
        ) : (
          <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-bg">
            {serialActive && (
              <div className="shrink-0 border-b border-line bg-surface-2 px-3.5 py-1.5 text-[11.5px] text-ink-2">
                The VM's serial console, beside the guest agent: it works when the guest is broken. Press Enter for a
                prompt. Everything typed here runs as root.
              </div>
            )}
            {openedThreads.map((n) => {
              const key = String(n);
              const isActive = selectedThread === n;
              return (
                <TerminalPane
                  key={`${box.id}:${n}`}
                  boxId={box.id}
                  thread={n === SERIAL ? 0 : n}
                  mode={n === SERIAL ? "serial" : "thread"}
                  theme={theme}
                  active={isActive}
                  fullscreen={fullscreen}
                  reconnectSeq={reconnectMap[key] ?? 0}
                  resumeFirst={threads.some((t) => t.n === n && !!t.agent && t.state === "exited")}
                  onCloseDrawer={onClose}
                  onToggleFullscreen={() => setFullscreen((f) => !f)}
                  onStateChange={(st) => setPaneStates((prev) => ({ ...prev, [key]: st }))}
                  onRegisterSender={(fn) => {
                    if (isActive) activeSenderRef.current = fn;
                  }}
                />
              );
            })}
          </div>
        )}

        {/* Mobile / toggleable touch key bar + quick-send */}
        {showKeyBar && isRunning && hasTarget && (
          <div className="border-t border-line bg-bg px-3 py-2">
            <div className="mb-2 flex gap-1.5 overflow-x-auto pb-0.5">
              {TOUCH_KEYS.map((k) => (
                <button
                  key={k.label}
                  type="button"
                  onClick={() => activeSenderRef.current?.(k.seq)}
                  className="h-8 shrink-0 rounded-[2px] border border-line-2 bg-surface-2 px-2.5 font-mono text-[11.5px] text-ink active:bg-surface-3"
                >
                  {k.label}
                </button>
              ))}
            </div>
            <form onSubmit={handleQuickSend} className="flex gap-2">
              <input
                type="text"
                value={quickInput}
                onChange={(e) => setQuickInput(e.target.value)}
                placeholder="Type or dictate a line to send to PTY..."
                className="h-8 flex-1 rounded-[2px] border border-line-2 bg-bg px-2.5 font-mono text-[12px] text-ink placeholder:text-ink-3"
              />
              <button
                type="submit"
                className="inline-flex h-8 items-center gap-1 rounded-[2px] bg-cta px-3 text-[11.5px] font-medium text-cta-ink hover:bg-cta-hover"
              >
                <Send className="h-5 w-5" />
                Send
              </button>
            </form>
          </div>
        )}

        {/* Footer status bar */}
        <div className="flex items-center justify-between border-t border-line bg-bg px-3.5 py-1.5 font-mono text-[11px] text-ink-3">
          <div className="flex min-w-0 items-center gap-3">
            <span className="truncate">
              {!isRunning
                ? box.state
                : !hasTarget
                  ? "idle"
                  : activeState.msg || activeState.status}
            </span>
            {isRunning && hasTarget && (
              <>
                <span>{serialActive ? "serial · root" : `#${selectedThread}`}</span>
                <span>
                  {activeState.cols}×{activeState.rows}
                </span>
              </>
            )}
          </div>
          <div className="hidden shrink-0 items-center gap-3 sm:flex">
            <span>Esc → PTY</span>
            <span>Ctrl+] detach</span>
            <span>Alt+Enter full screen</span>
          </div>
        </div>
      </div>
    </div>
  );
}
