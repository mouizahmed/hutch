import { useEffect, useRef, useState } from "react";
import {
  PixelClose as X,
  PixelCollapse as Minimize2,
  PixelExpand as Maximize2,
  PixelKeyboard as Keyboard,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelSend as Send,
} from "./PixelIcons";
import { api, type Box, type Thread } from "../lib/api";

interface ConsoleDrawerProps {
  box: Box;
  initialThread?: number;
  initialShell?: boolean;
  onClose: () => void;
  onWake: () => Promise<void>;
  onNewThread: (agent?: string) => Promise<Thread | null>;
}

interface GhosttyMod {
  init: () => Promise<void>;
  Terminal: new (opts: Record<string, unknown>) => {
    cols: number;
    rows: number;
    loadAddon: (addon: unknown) => void;
    open: (el: HTMLElement) => void;
    write: (data: string | Uint8Array) => void;
    onData: (cb: (data: string) => void) => void;
    onResize: (cb: (ev: { cols: number; rows: number }) => void) => void;
    focus?: () => void;
    dispose: () => void;
  };
  FitAddon: new () => { fit: () => void; dispose: () => void };
}

let ghosttyPromise: Promise<GhosttyMod> | null = null;
function loadGhostty(): Promise<GhosttyMod> {
  if (!ghosttyPromise) {
    ghosttyPromise = import("ghostty-web").then(async (m) => {
      const mod = m as unknown as GhosttyMod;
      await mod.init();
      return mod;
    });
  }
  return ghosttyPromise;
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

export function ConsoleDrawer({
  box,
  initialThread,
  initialShell,
  onClose,
  onWake,
  onNewThread,
}: ConsoleDrawerProps) {
  const [selected, setSelected] = useState<{ thread?: number; shell?: boolean }>(() => {
    if (initialShell) return { shell: true };
    if (initialThread && initialThread > 0) return { thread: initialThread, shell: false };
    const first = (box.threads ?? [])[0];
    return first ? { thread: first.n, shell: false } : { shell: true };
  });
  const [fullscreen, setFullscreen] = useState(() => window.innerWidth <= 860);
  const [showKeyBar, setShowKeyBar] = useState(() => window.innerWidth <= 860);
  const [status, setStatus] = useState<"connecting" | "connected" | "closed" | "error">("connecting");
  const [statusMsg, setStatusMsg] = useState("");
  const [sizeText, setSizeText] = useState("80×24");
  const [reconnectSeq, setReconnectSeq] = useState(0);
  const [quickInput, setQuickInput] = useState("");
  const [cachedConsole, setCachedConsole] = useState("");
  const [waking, setWaking] = useState(false);

  const termWrapRef = useRef<HTMLDivElement>(null);
  const wsRef = useRef<WebSocket | null>(null);
  const encoderRef = useRef(new TextEncoder());
  const isRunning = box.state === "running";

  // Load cached console output for asleep boxes without waking them.
  useEffect(() => {
    if (isRunning) return;
    let cancelled = false;
    void api
      .consoleBox(box.id)
      .then((res) => {
        if (!cancelled) setCachedConsole(res.console ?? "");
      })
      .catch(() => {
        if (!cancelled) setCachedConsole("");
      });
    return () => {
      cancelled = true;
    };
  }, [box.id, isRunning]);

  // Keyboard ownership:
  // - Ctrl+] ALWAYS detaches and closes the console (even when PTY has focus).
  // - Alt+Enter toggles full screen.
  // - Esc goes to the PTY when focus is inside the terminal; closes drawer only when focus is outside.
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
        const insideTerm = termWrapRef.current?.contains(document.activeElement) ?? false;
        if (!insideTerm) {
          e.preventDefault();
          onClose();
        }
      }
    };
    window.addEventListener("keydown", onKeyDown, true);
    return () => window.removeEventListener("keydown", onKeyDown, true);
  }, [onClose]);

  // Mount Ghostty WASM terminal + WebSocket when running.
  useEffect(() => {
    if (!isRunning) return;
    let disposed = false;
    let term: InstanceType<GhosttyMod["Terminal"]> | null = null;
    let fit: InstanceType<GhosttyMod["FitAddon"]> | null = null;
    let ws: WebSocket | null = null;
    let resizeObs: ResizeObserver | null = null;
    let cleanupVis: (() => void) | undefined;

    setStatus("connecting");
    setStatusMsg("");

    const start = async () => {
      let mod: GhosttyMod;
      try {
        mod = await loadGhostty();
      } catch (err) {
        if (!disposed) {
          setStatus("error");
          setStatusMsg(err instanceof Error ? err.message : "Failed to load Ghostty WASM");
        }
        return;
      }
      if (disposed || !termWrapRef.current) return;

      term = new mod.Terminal({
        fontSize: window.innerWidth <= 860 ? 11.5 : 13,
        fontFamily: '"JetBrains Mono", "Adwaita Mono", ui-monospace, SFMono-Regular, Menlo, monospace',
        cursorBlink: true,
        scrollback: 5000,
        theme: {
          background: "#000000",
          foreground: "#f2f2f2",
          cursor: "#5a7bff",
          selectionBackground: "#3553d155",
          black: "#000000",
          red: "#ff6b6b",
          green: "#4cc26a",
          yellow: "#e3b341",
          blue: "#5a7bff",
          magenta: "#c792ea",
          cyan: "#73daca",
          white: "#f2f2f2",
        },
      });
      fit = new mod.FitAddon();
      term.loadAddon(fit);
      term.open(termWrapRef.current);
      fit.fit();

      const cols = Math.max(20, term.cols || 80);
      const rows = Math.max(6, term.rows || 24);
      setSizeText(`${cols}×${rows}`);

      const url = api.attachWSURL(box.id, {
        thread: selected.thread,
        shell: selected.shell,
        rows,
        cols,
      });
      ws = new WebSocket(url);
      ws.binaryType = "arraybuffer";
      wsRef.current = ws;

      const sendBinary = (data: string) => {
        if (ws && ws.readyState === WebSocket.OPEN) {
          ws.send(encoderRef.current.encode(data));
        }
      };
      const sendResize = (r: number, c: number) => {
        setSizeText(`${c}×${r}`);
        if (ws && ws.readyState === WebSocket.OPEN && r > 0 && c > 0) {
          ws.send(JSON.stringify({ type: "resize", rows: r, cols: c }));
        }
      };

      term.onData((data) => {
        // Intercept Ctrl+] (0x1d) at PTY input boundary too so it detaches cleanly.
        if (data === "\x1d") {
          onClose();
          return;
        }
        sendBinary(data);
      });
      term.onResize(({ cols: c, rows: r }) => sendResize(r, c));

      resizeObs = new ResizeObserver(() => {
        if (!disposed && fit) fit.fit();
      });
      resizeObs.observe(termWrapRef.current);

      const onVis = () => {
        if (ws && ws.readyState === WebSocket.OPEN) {
          ws.send(
            JSON.stringify({
              type: "visibility",
              visibility: document.visibilityState === "visible" ? "active" : "background",
            }),
          );
        }
      };
      document.addEventListener("visibilitychange", onVis);
      cleanupVis = () => document.removeEventListener("visibilitychange", onVis);

      ws.onopen = () => {
        if (!disposed) {
          setStatus("connected");
          fit?.fit();
          if (term) {
            sendResize(term.rows, term.cols);
            term.focus?.();
          }
        }
      };

      ws.onmessage = (ev) => {
        if (disposed || !term) return;
        if (ev.data instanceof ArrayBuffer) {
          term.write(new Uint8Array(ev.data));
          return;
        }
        if (typeof ev.data === "string") {
          try {
            const msg = JSON.parse(ev.data) as { type: string; exit_code?: number; error?: string };
            if (msg.type === "exit") {
              term.write(`\r\n\x1b[90m[exited ${msg.exit_code ?? 0}]\x1b[0m\r\n`);
              setStatus("closed");
              setStatusMsg(`Exited (${msg.exit_code ?? 0})`);
            } else if (msg.type === "error") {
              setStatus("error");
              setStatusMsg(msg.error ?? "Terminal error");
            }
          } catch {
            term.write(ev.data);
          }
        }
      };

      ws.onerror = () => {
        if (!disposed) {
          setStatus("error");
          setStatusMsg("Connection error");
        }
      };
      ws.onclose = () => {
        if (!disposed) setStatus((prev) => (prev === "error" ? prev : "closed"));
      };
    };

    void start();

    return () => {
      disposed = true;
      cleanupVis?.();
      resizeObs?.disconnect();
      ws?.close();
      wsRef.current = null;
      fit?.dispose();
      term?.dispose();
    };
  }, [box.id, isRunning, selected.thread, selected.shell, reconnectSeq, onClose]);

  const sendSeq = (seq: string) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN) {
      ws.send(encoderRef.current.encode(seq));
    }
  };

  const handleQuickSend = (e: React.FormEvent) => {
    e.preventDefault();
    if (!quickInput) return;
    sendSeq(quickInput + "\r");
    setQuickInput("");
  };

  const handleWakeAttach = async () => {
    setWaking(true);
    try {
      await onWake();
    } finally {
      setWaking(false);
    }
  };

  const handleCreate = async (agent?: string) => {
    const th = await onNewThread(agent);
    if (th) {
      setSelected({ thread: th.n, shell: false });
    }
  };

  const threads = box.threads ?? [];

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end bg-[var(--scrim)]"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className={`flex h-full flex-col border-l border-line bg-[#000000] text-[#f2f2f2] transition-[width] duration-200 ${
          fullscreen ? "w-full border-l-0" : "w-full md:w-[min(1120px,82vw)]"
        }`}
      >
        {/* Console header */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-[#222222] bg-[#000000] px-3 py-2">
          <div className="flex flex-wrap items-center gap-1.5">
            <span
              className={`h-2 w-2 rounded-full ${
                isRunning
                  ? status === "connected"
                    ? "bg-[#3fb950]"
                    : status === "error"
                      ? "bg-[#ff6b6b]"
                      : "bg-[#d29922]"
                  : "bg-[#9b97ff]"
              }`}
            />
            <span className="mr-2 font-mono text-[13px] font-medium text-white">{box.id}</span>

            <button
              type="button"
              onClick={() => setSelected({ shell: true })}
              className={`rounded-[3px] border px-2 py-1 font-mono text-[12px] ${
                selected.shell
                  ? "border-[#3553d1] bg-[#0d142b] text-white"
                  : "border-[#222222] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
              }`}
            >
              shell
            </button>

            {threads.map((th: Thread) => {
              const active = !selected.shell && selected.thread === th.n;
              return (
                <button
                  key={th.n}
                  type="button"
                  onClick={() => setSelected({ thread: th.n, shell: false })}
                  className={`inline-flex items-center gap-1.5 rounded-[3px] border px-2 py-1 font-mono text-[12px] ${
                    active
                      ? "border-[#3553d1] bg-[#0d142b] text-white"
                      : "border-[#222222] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
                  }`}
                >
                  <span>
                    #{th.n} {th.title || th.agent || "thread"}
                  </span>
                  {th.unread && <span className="h-1.5 w-1.5 rounded-full bg-[#5a7bff]" />}
                </button>
              );
            })}

            {isRunning && (
              <>
                <button
                  type="button"
                  onClick={() => void handleCreate("claude")}
                  className="inline-flex items-center gap-1 rounded-[3px] border border-[#222222] px-2 py-1 text-[12px] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
                >
                  <Plus className="h-3 w-3" />
                  Claude
                </button>
                <button
                  type="button"
                  onClick={() => void handleCreate()}
                  className="inline-flex items-center gap-1 rounded-[3px] border border-[#222222] px-2 py-1 text-[12px] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
                >
                  <Plus className="h-3 w-3" />
                  Shell
                </button>
              </>
            )}
          </div>

          <div className="flex items-center gap-1.5">
            <button
              type="button"
              onClick={() => setShowKeyBar((v) => !v)}
              title="Toggle touch key bar"
              className={`inline-flex h-7 items-center gap-1 rounded-[3px] border px-2 text-[12px] ${
                showKeyBar
                  ? "border-[#3553d1] bg-[#0d142b] text-white"
                  : "border-[#222222] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
              }`}
            >
              <Keyboard className="h-3.5 w-3.5" />
            </button>
            {isRunning && (
              <button
                type="button"
                onClick={() => setReconnectSeq((n) => n + 1)}
                title="Reconnect PTY"
                className="inline-flex h-7 items-center gap-1 rounded-[3px] border border-[#222222] px-2 text-[12px] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
              >
                <RefreshCw className="h-3.5 w-3.5" />
              </button>
            )}
            <button
              type="button"
              onClick={() => setFullscreen((f) => !f)}
              title="Full screen (Alt+Enter)"
              className="inline-flex h-7 items-center gap-1 rounded-[3px] border border-[#222222] px-2 text-[12px] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
            >
              {fullscreen ? <Minimize2 className="h-3.5 w-3.5" /> : <Maximize2 className="h-3.5 w-3.5" />}
            </button>
            <button
              type="button"
              onClick={onClose}
              title="Detach & close (Ctrl+])"
              className="inline-flex h-7 items-center gap-1 rounded-[3px] border border-[#222222] px-2.5 text-[12px] text-[#a3a3a3] hover:border-[#303030] hover:text-white"
            >
              <X className="h-3.5 w-3.5" />
              Close
            </button>
          </div>
        </div>

        {/* Terminal canvas OR asleep cached scrollback + Wake & attach overlay */}
        {!isRunning ? (
          <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-[#000000]">
            <pre className="flex-1 overflow-auto p-5 font-mono text-[12px] leading-5 text-[#737373]">
              {cachedConsole || "No cached console output."}
            </pre>
            <div className="absolute inset-0 flex items-center justify-center bg-black/75 p-6">
              <div className="w-full max-w-sm rounded-[4px] border border-[#303030] bg-[#000000] p-5 text-center">
                <div className="mb-1 text-[14px] font-medium text-white">Box {box.id} is {box.state}</div>
                <p className="mb-4 text-[12.5px] text-[#a3a3a3]">
                  Inspecting cached console output does not wake the box. Wake it to attach an interactive Ghostty PTY.
                </p>
                <button
                  type="button"
                  disabled={waking}
                  onClick={() => void handleWakeAttach()}
                  className="inline-flex h-9 items-center justify-center gap-2 rounded-[4px] bg-white px-4 text-[13px] font-medium text-black hover:bg-[#e5e5e5] disabled:opacity-50"
                >
                  <Play className="h-3.5 w-3.5" />
                  {waking ? "Waking..." : "Wake & attach"}
                </button>
              </div>
            </div>
          </div>
        ) : (
          <div ref={termWrapRef} className="relative min-h-0 flex-1 overflow-hidden bg-[#000000] p-2" />
        )}

        {/* Mobile / toggleable touch key bar + dictation quick-send */}
        {showKeyBar && isRunning && (
          <div className="border-t border-[#222222] bg-[#000000] px-3 py-2">
            <div className="mb-2 flex gap-1.5 overflow-x-auto pb-0.5">
              {TOUCH_KEYS.map((k) => (
                <button
                  key={k.label}
                  type="button"
                  onClick={() => sendSeq(k.seq)}
                  className="h-8 shrink-0 rounded-[3px] border border-[#303030] bg-[#0a0a0a] px-2.5 font-mono text-[12px] text-white active:bg-[#141414]"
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
                className="h-8 flex-1 rounded-[3px] border border-[#303030] bg-[#000000] px-2.5 font-mono text-[12.5px] text-white placeholder-[#737373]"
              />
              <button
                type="submit"
                className="inline-flex h-8 items-center gap-1.5 rounded-[3px] bg-white px-3 text-[12.5px] font-medium text-black hover:bg-[#e5e5e5]"
              >
                <Send className="h-3 w-3" />
                Send
              </button>
            </form>
          </div>
        )}

        {/* Console status footer */}
        <div className="flex flex-wrap items-center justify-between gap-2 border-t border-[#222222] bg-[#000000] px-3 py-1.5 font-mono text-[11px] text-[#737373]">
          <div className="flex items-center gap-3">
            <span>
              ghostty-web · {isRunning ? (statusMsg || status) : "cached"}
            </span>
            <span>
              /attach?{selected.shell ? "shell=true" : `thread=${selected.thread ?? 1}`} · {sizeText}
            </span>
          </div>
          <div className="hidden items-center gap-3 sm:flex">
            <span>Esc → PTY</span>
            <span>Ctrl+] detach</span>
            <span>Alt+Enter full screen</span>
          </div>
        </div>
      </div>
    </div>
  );
}
