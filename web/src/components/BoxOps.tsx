import { useEffect, useRef, useState } from "react";
import {
  PixelClose as X,
  PixelCopy as Copy,
  PixelExternalLink as ExternalLink,
  PixelSend as Send,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { ModalFrame } from "./Modals";
import { TerminalPane, TOUCH_KEYS, type PaneState } from "./ConsoleDrawer";
import { copyText } from "../lib/clipboard";
import { api, APIError, type Box, type ExecResult, type Thread, type Worker } from "../lib/api";

const inputCls =
  "h-9 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[13px] text-ink placeholder-ink-3";
const labelCls = "mb-1.5 block text-[12px] font-medium text-ink-2";
const primaryBtn =
  "h-8.5 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45";
const secondaryBtn =
  "h-8.5 rounded-[2px] border border-line-2 px-3 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink";

function ErrorNote({ msg }: { msg: string | null }) {
  if (!msg) return null;
  return (
    <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12.5px] whitespace-pre-wrap break-words text-err">
      {msg}
    </div>
  );
}

function errText(err: unknown, fallback: string): string {
  return err instanceof Error ? err.message : fallback;
}

/** Asleep boxes wake only when the user says so; this asks before an action that wakes. */
function WakeNote({ box }: { box: Box }) {
  if (box.state === "running") return null;
  return (
    <div className="rounded-[2px] border border-line-2 bg-sleep-bg px-3 py-2 text-[12.5px] text-ink-2">
      <span className="font-mono text-ink">{box.id}</span> is {box.state}; this wakes it.
    </div>
  );
}

export function ResizeModal({
  box,
  onClose,
  onSubmit,
}: {
  box: Box;
  onClose: () => void;
  onSubmit: (body: { vcpus?: number; mem_mib?: number; disk_bytes?: number }) => void;
}) {
  const [vcpus, setVcpus] = useState(String(box.vcpus || 2));
  const [memGiB, setMemGiB] = useState(String(Math.max(1, Math.round((box.mem_mib || 2048) / 1024))));
  const [diskGiB, setDiskGiB] = useState("");
  const [error, setError] = useState<string | null>(null);

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    const v = Number.parseInt(vcpus, 10);
    const m = Number.parseFloat(memGiB);
    const d = diskGiB.trim() ? Number.parseFloat(diskGiB) : 0;
    if (!(v > 0) || !(m > 0) || d < 0 || Number.isNaN(d)) {
      setError("Sizes must be positive numbers.");
      return;
    }
    const body: { vcpus?: number; mem_mib?: number; disk_bytes?: number } = {};
    if (v !== box.vcpus) body.vcpus = v;
    const mib = Math.round(m * 1024);
    if (mib !== box.mem_mib) body.mem_mib = mib;
    if (d > 0) body.disk_bytes = Math.round(d * 1024 ** 3);
    if (Object.keys(body).length === 0) {
      setError("Nothing to change.");
      return;
    }
    onSubmit(body);
    onClose();
  };

  return (
    <ModalFrame title={`Resize ${box.id}`} footerHint="POST /v1/boxes/{id}/resize" onClose={onClose}>
      <form onSubmit={submit} className="space-y-4">
        <ErrorNote msg={error} />
        <div className="grid grid-cols-3 gap-3">
          <div>
            <label className={labelCls}>vCPUs</label>
            <input type="number" min={1} max={64} value={vcpus} onChange={(e) => setVcpus(e.target.value)} className={inputCls} />
          </div>
          <div>
            <label className={labelCls}>Memory (GiB)</label>
            <input type="number" min={0.5} step={0.5} value={memGiB} onChange={(e) => setMemGiB(e.target.value)} className={inputCls} />
          </div>
          <div>
            <label className={labelCls}>Disk (GiB)</label>
            <input
              type="number"
              min={1}
              value={diskGiB}
              placeholder="unchanged"
              onChange={(e) => setDiskGiB(e.target.value)}
              className={inputCls}
            />
          </div>
        </div>
        <p className="text-[12.5px] text-ink-2">
          {box.state === "running"
            ? "An awake box is snapshotted, resized and booted again; its terminals come back. If it no longer fits its machine, it moves."
            : "The box stays asleep and wakes with the new size."}{" "}
          Disks only grow.
        </p>
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button type="submit" className={primaryBtn}>
            Resize
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function MoveModal({
  box,
  workers,
  onClose,
  onSubmit,
}: {
  box: Box;
  workers: Worker[];
  onClose: () => void;
  onSubmit: (body: { to?: string }) => void;
}) {
  const current = box.worker || "";
  const others = workers.filter((w) => w.id !== current && w.name !== box.machine);
  const [to, setTo] = useState("");

  return (
    <ModalFrame title={`Move ${box.id}`} footerHint="POST /v1/boxes/{id}/move" onClose={onClose}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          onSubmit(to ? { to } : {});
          onClose();
        }}
        className="space-y-4"
      >
        <div className="text-[13px] text-ink-2">
          Now on <span className="font-mono text-ink">{box.machine || box.worker || "this machine"}</span>.
        </div>
        <div>
          <label className={labelCls}>Destination</label>
          <select value={to} onChange={(e) => setTo(e.target.value)} className={inputCls}>
            <option value="">Any machine with room (scheduler picks)</option>
            {others.map((w) => (
              <option key={w.id} value={w.name || w.id} disabled={!w.online}>
                {w.name || w.id}
                {w.class ? ` · ${w.class}` : ""}
                {!w.online ? " · offline" : ""}
              </option>
            ))}
          </select>
        </div>
        <p className="text-[12.5px] text-ink-2">
          Same snapshot class: a warm move, processes and all. Another class: a cold move; the disk moves, agents come
          back exited and can be resumed. A move waits while no machine has room.
        </p>
        {others.length === 0 && (
          <div className="flex items-center gap-2 rounded-[2px] border border-line-2 px-3 py-2 text-[12.5px] text-ink-2">
            <AlertTriangle className="h-4 w-4 text-warn" />
            There is no other machine. Add one under Machines first.
          </div>
        )}
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button type="submit" disabled={others.length === 0} className={primaryBtn}>
            Move
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function OpenPRModal({
  box,
  onClose,
  onNotify,
}: {
  box: Box;
  onClose: () => void;
  onNotify: (msg: string) => void;
}) {
  const [base, setBase] = useState(box.base ?? "");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [draft, setDraft] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [url, setUrl] = useState<string | null>(null);

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      const res = await api.openPR(
        box.id,
        { base: base.trim() || undefined, title: title.trim() || undefined, body, draft },
        box.state !== "running",
      );
      if (res.url) {
        setUrl(res.url);
        onNotify("Pull request opened");
      } else {
        setError(res.stdout || "gh finished without printing a pull request URL.");
      }
    } catch (err) {
      setError(errText(err, "Failed to open pull request"));
    } finally {
      setBusy(false);
    }
  };

  if (url) {
    return (
      <ModalFrame title="Pull request opened" onClose={onClose}>
        <div className="space-y-4">
          <a
            href={url}
            target="_blank"
            rel="noopener noreferrer"
            className="flex items-center gap-2 break-all font-mono text-[13px] text-accent-ink hover:underline"
          >
            <ExternalLink className="h-4 w-4 shrink-0" />
            {url}
          </a>
          <div className="flex justify-end gap-2">
            <button
              type="button"
              onClick={() => void copyText(url).then(() => onNotify("Copied pull request URL"))}
              className={`${secondaryBtn} inline-flex items-center gap-1.5`}
            >
              <Copy className="h-3.5 w-3.5" />
              Copy
            </button>
            <button type="button" onClick={onClose} className={primaryBtn}>
              Done
            </button>
          </div>
        </div>
      </ModalFrame>
    );
  }

  return (
    <ModalFrame title={`Open pull request from ${box.id}`} footerHint="POST /v1/boxes/{id}/pr · gh pr create" onClose={onClose}>
      <form onSubmit={submit} className="space-y-4">
        <ErrorNote msg={error} />
        <WakeNote box={box} />
        <div className="text-[12.5px] text-ink-2">
          Pushes <span className="font-mono text-ink">{box.branch || "the box's branch"}</span> (never forced) and runs{" "}
          <span className="font-mono">gh pr create</span> in the box. Uncommitted changes stop it; commit them first.
        </div>
        <div className="grid grid-cols-[1fr_auto] items-end gap-3">
          <div>
            <label className={labelCls}>Base branch</label>
            <input value={base} onChange={(e) => setBase(e.target.value)} placeholder="main" className={inputCls} />
          </div>
          <label className="flex h-9 items-center gap-2 text-[13px] text-ink-2">
            <input type="checkbox" checked={draft} onChange={(e) => setDraft(e.target.checked)} />
            Draft
          </label>
        </div>
        <div>
          <label className={labelCls}>Title (empty: from the commits)</label>
          <input value={title} onChange={(e) => setTitle(e.target.value)} className={inputCls} />
        </div>
        {title.trim() && (
          <div>
            <label className={labelCls}>Description</label>
            <textarea
              rows={5}
              value={body}
              onChange={(e) => setBody(e.target.value)}
              className="w-full rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-[12.5px] text-ink"
            />
          </div>
        )}
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button type="submit" disabled={busy} className={primaryBtn}>
            {busy ? "Pushing..." : "Push & open PR"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

interface ExecRun extends ExecResult {
  command: string;
  dir: string;
  ms: number;
}

export function ExecDrawer({ box, onClose }: { box: Box; onClose: () => void }) {
  const [command, setCommand] = useState("");
  const [dir, setDir] = useState("/workspace");
  const [asRoot, setAsRoot] = useState(false);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [runs, setRuns] = useState<ExecRun[]>([]);
  const [histIdx, setHistIdx] = useState(-1);
  const inputRef = useRef<HTMLInputElement>(null);
  const endRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    inputRef.current?.focus();
  }, []);
  useEffect(() => {
    endRef.current?.scrollIntoView({ behavior: "auto" });
  }, [runs.length, error]);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const run = async (e: React.FormEvent) => {
    e.preventDefault();
    const cmd = command.trim();
    if (!cmd || busy) return;
    setBusy(true);
    setError(null);
    const started = performance.now();
    try {
      const res = await api.execBox(
        box.id,
        { command: cmd, dir: dir.trim() || undefined, user: asRoot ? "root" : "dev" },
        box.state !== "running",
      );
      setRuns((prev) => [...prev, { ...res, command: cmd, dir: dir.trim(), ms: Math.round(performance.now() - started) }]);
      setCommand("");
      setHistIdx(-1);
    } catch (err) {
      setError(errText(err, "Command failed to start"));
    } finally {
      setBusy(false);
      inputRef.current?.focus();
    }
  };

  const history = runs.map((r) => r.command);
  const onHistoryKey = (e: React.KeyboardEvent<HTMLInputElement>) => {
    if (history.length === 0) return;
    if (e.key === "ArrowUp") {
      e.preventDefault();
      const next = histIdx < 0 ? history.length - 1 : Math.max(0, histIdx - 1);
      setHistIdx(next);
      setCommand(history[next]);
    } else if (e.key === "ArrowDown" && histIdx >= 0) {
      e.preventDefault();
      const next = histIdx + 1;
      if (next >= history.length) {
        setHistIdx(-1);
        setCommand("");
      } else {
        setHistIdx(next);
        setCommand(history[next]);
      }
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end bg-[var(--scrim)]"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className="flex h-full w-full flex-col border-l border-line bg-bg md:w-[min(920px,80vw)]">
        <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
          <div className="min-w-0">
            <h2 className="text-[14px] font-semibold text-ink">Run a command</h2>
            <div className="font-mono text-[12px] text-ink-3">
              {box.id} · one-shot, no TTY · POST /v1/boxes/{"{id}"}/exec
            </div>
          </div>
          <button
            type="button"
            aria-label="Close"
            onClick={onClose}
            className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
        <div className="flex-1 space-y-4 overflow-y-auto p-5">
          {runs.length === 0 && !error && (
            <div className="text-[13px] text-ink-3">
              Runs with <span className="font-mono">sh -lc</span>; stdout, stderr and the exit code come back when it
              finishes. For interactive programs open a terminal instead.
            </div>
          )}
          {runs.map((r, i) => (
            <div key={i} className="rounded-[2px] border border-line bg-surface">
              <div className="flex items-center justify-between gap-3 border-b border-line px-3.5 py-2 font-mono text-[12px]">
                <span className="min-w-0 truncate text-ink">
                  <span className="text-ink-3">{r.dir || "~"} $</span> {r.command}
                </span>
                <span className={`shrink-0 ${r.exit_code === 0 ? "text-ok" : "text-err"}`}>
                  exit {r.exit_code} · {r.ms} ms
                </span>
              </div>
              <pre className="max-h-[50vh] overflow-auto p-3.5 font-mono text-[12px] leading-5 whitespace-pre-wrap break-words">
                {r.stdout && <span className="text-ink">{r.stdout}</span>}
                {r.stderr && <span className="text-warn">{r.stderr}</span>}
                {!r.stdout && !r.stderr && <span className="text-ink-3">(no output)</span>}
              </pre>
            </div>
          ))}
          <ErrorNote msg={error} />
          <div ref={endRef} />
        </div>
        <form onSubmit={run} className="space-y-2 border-t border-line p-3.5">
          {box.state !== "running" && <WakeNote box={box} />}
          <div className="flex flex-wrap items-center gap-2">
            <input
              value={dir}
              onChange={(e) => setDir(e.target.value)}
              aria-label="Working directory"
              className="h-9 w-[180px] rounded-[2px] border border-line-2 bg-bg px-2.5 font-mono text-[12.5px] text-ink"
            />
            <label className="flex items-center gap-1.5 text-[12.5px] text-ink-2">
              <input type="checkbox" checked={asRoot} onChange={(e) => setAsRoot(e.target.checked)} />
              root
            </label>
          </div>
          <div className="flex gap-2">
            <input
              ref={inputRef}
              value={command}
              onChange={(e) => setCommand(e.target.value)}
              onKeyDown={onHistoryKey}
              placeholder="go test ./..."
              autoCapitalize="off"
              autoCorrect="off"
              spellCheck={false}
              className="h-9 flex-1 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[13px] text-ink placeholder-ink-3"
            />
            <button type="submit" disabled={busy || !command.trim()} className={primaryBtn}>
              {busy ? "Running..." : "Run"}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}

export function SerialConsoleDrawer({
  box,
  theme,
  onClose,
}: {
  box: Box;
  theme: "light" | "dark";
  onClose: () => void;
}) {
  const [state, setState] = useState<PaneState>({ status: "connecting", msg: "", cols: 80, rows: 24 });
  const [reconnect, setReconnect] = useState(0);
  const [fullscreen, setFullscreen] = useState(() => window.innerWidth <= 860);
  const senderRef = useRef<((seq: string) => void) | null>(null);
  const isRunning = box.state === "running";

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end bg-[var(--scrim)]"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className={`flex h-full flex-col border-l border-line bg-bg text-ink ${
          fullscreen ? "w-full border-l-0" : "w-full md:w-[min(1040px,82vw)]"
        }`}
      >
        <div className="flex h-11 shrink-0 items-center justify-between gap-2 border-b border-line px-3.5">
          <div className="flex min-w-0 items-center gap-2">
            <span
              className={`h-2 w-2 shrink-0 rounded-full ${
                state.status === "connected" ? "bg-ok-dot" : state.status === "error" ? "bg-err" : "bg-warn-dot"
              }`}
            />
            <span className="font-mono text-[13px] font-medium">{box.id}</span>
            <span className="rounded-[2px] border border-warn px-1.5 font-mono text-[11px] text-warn">serial · root</span>
          </div>
          <div className="flex items-center gap-1">
            <button
              type="button"
              onClick={() => setReconnect((n) => n + 1)}
              className="h-8 rounded-[2px] px-2.5 text-[12.5px] text-ink-2 hover:bg-surface-2 hover:text-ink"
            >
              Reconnect
            </button>
            <button
              type="button"
              onClick={() => setFullscreen((f) => !f)}
              className="h-8 rounded-[2px] px-2.5 text-[12.5px] text-ink-2 hover:bg-surface-2 hover:text-ink"
            >
              {fullscreen ? "Window" : "Full screen"}
            </button>
            <button
              type="button"
              aria-label="Close"
              onClick={onClose}
              className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 hover:bg-err-bg hover:text-err"
            >
              <X className="h-4 w-4" />
            </button>
          </div>
        </div>
        <div className="border-b border-line bg-surface-2 px-3.5 py-2 text-[12px] text-ink-2">
          The VM's serial console, beside the guest agent: it works when the guest is broken. Press Enter for a login
          prompt. Everything typed here runs as root; closing the drawer leaves the console as it is.
        </div>
        {isRunning ? (
          <div className="relative flex min-h-0 flex-1 flex-col overflow-hidden">
            <TerminalPane
              key={`${box.id}:serial`}
              boxId={box.id}
              thread={0}
              mode="serial"
              theme={theme}
              active
              fullscreen={fullscreen}
              reconnectSeq={reconnect}
              onCloseDrawer={onClose}
              onToggleFullscreen={() => setFullscreen((f) => !f)}
              onStateChange={setState}
              onRegisterSender={(fn) => {
                senderRef.current = fn;
              }}
            />
          </div>
        ) : (
          <div className="flex flex-1 items-center justify-center p-6 text-center text-[13px] text-ink-2">
            {box.id} is {box.state}. The serial console needs a running VM, and opening it never wakes the box.
          </div>
        )}
        {isRunning && (
          <div className="flex gap-1.5 overflow-x-auto border-t border-line px-3 py-2">
            {TOUCH_KEYS.map((k) => (
              <button
                key={k.label}
                type="button"
                onClick={() => senderRef.current?.(k.seq)}
                className="h-8 shrink-0 rounded-[2px] border border-line-2 bg-surface-2 px-2.5 font-mono text-[12px] text-ink"
              >
                {k.label}
              </button>
            ))}
          </div>
        )}
        <div className="flex items-center justify-between border-t border-line px-3.5 py-1.5 font-mono text-[11px] text-ink-3">
          <span className="truncate">{state.msg || state.status}</span>
          <span>
            {state.cols}×{state.rows}
          </span>
        </div>
      </div>
    </div>
  );
}

/** Types a message into an agent's terminal, as hutch send does (paste, then Enter). */
export function ThreadReply({
  box,
  thread,
  onNotify,
  onDone,
}: {
  box: Box;
  thread: Thread;
  onNotify: (msg: string) => void;
  onDone: () => void;
}) {
  const [msg, setMsg] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const ref = useRef<HTMLTextAreaElement>(null);

  useEffect(() => {
    ref.current?.focus();
  }, []);

  const send = async () => {
    const text = msg.trim();
    if (!text || busy) return;
    setBusy(true);
    setError(null);
    try {
      await api.sendToThread(box.id, thread.n, text, box.state !== "running");
      onNotify(`Sent to ${box.id}/${thread.n}`);
      setMsg("");
      onDone();
    } catch (err) {
      setError(err instanceof APIError && err.code === "thread_exited" ? err.message : errText(err, "Failed to send"));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-2 bg-surface-2 px-5 py-3">
      <div className="flex gap-2">
        <textarea
          ref={ref}
          rows={2}
          value={msg}
          onChange={(e) => setMsg(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Enter" && !e.shiftKey && !e.nativeEvent.isComposing) {
              e.preventDefault();
              void send();
            } else if (e.key === "Escape") {
              onDone();
            }
          }}
          placeholder={`Message #${thread.n} ${thread.title || thread.agent || ""} (Enter sends, Shift+Enter for a new line)`}
          className="min-h-[44px] flex-1 resize-y rounded-[2px] border border-line-2 bg-bg p-2.5 text-[13px] text-ink placeholder-ink-3"
        />
        <button
          type="button"
          disabled={busy || !msg.trim()}
          onClick={() => void send()}
          className="inline-flex items-center gap-1.5 self-end rounded-[2px] bg-cta px-3 py-2 text-[12.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
        >
          <Send className="h-3.5 w-3.5" />
          {busy ? "Sending" : "Send"}
        </button>
      </div>
      {box.state !== "running" && <WakeNote box={box} />}
      <ErrorNote msg={error} />
    </div>
  );
}
