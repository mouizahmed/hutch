import { useEffect, useMemo, useRef, useState } from "react";
import {
  PixelClose as X,
  PixelCopy as Copy,
  PixelExternalLink as ExternalLink,
  PixelSend as Send,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";
import { ModalFrame } from "./Modals";
import { PixelServer as Server } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { copyText } from "../lib/clipboard";
import { api, APIError, type Box, type DetachedCommand, type ExecResult, type GitRepo, type GitStatus, type Thread, type Worker, errText } from "../lib/api";
import { useAction } from "../lib/hooks";
import { Spinner } from "./Loading";

const inputCls =
  "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
const labelCls = "mb-1.5 block text-[11.5px] font-medium text-ink-2";
const primaryBtn =
  "h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45";
const secondaryBtn =
  "h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink";

function ErrorNote({ msg }: { msg: string | null }) {
  if (!msg) return null;
  return (
    <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12px] whitespace-pre-wrap break-words text-err">
      {msg}
    </div>
  );
}


/** Asleep boxes wake only when the user says so; this asks before an action that wakes. */
function WakeNote({ box }: { box: Box }) {
  if (box.state === "running") return null;
  return (
    <div className="rounded-[2px] border border-line-2 bg-sleep-bg px-3 py-2 text-[12px] text-ink-2">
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
  onSubmit: (body: { vcpus?: number | undefined; mem_mib?: number | undefined; disk_bytes?: number | undefined }) => void;
}) {
  const [vcpus, setVcpus] = useState(String(box.vcpus || 2));
  const [memGiB, setMemGiB] = useState(String(Math.max(1, Math.round((box.mem_mib || 2048) / 1024))));
  const [diskGiB, setDiskGiB] = useState("");
  const [error, setError] = useState<string | null>(null);

  const submit = (e: React.SyntheticEvent) => {
    e.preventDefault();
    const v = Number.parseInt(vcpus, 10);
    const m = Number.parseFloat(memGiB);
    const d = diskGiB.trim() ? Number.parseFloat(diskGiB) : 0;
    if (!(v > 0) || !(m > 0) || d < 0 || Number.isNaN(d)) {
      setError("Sizes must be positive numbers.");
      return;
    }
    const body: { vcpus?: number | undefined; mem_mib?: number | undefined; disk_bytes?: number | undefined } = {};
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
        <p className="text-[12px] text-ink-2">
          {box.state === "running"
            ? "An awake box is snapshotted, resized and booted again: its processes stop. Agents resume their sessions when you open them; shells and commands don't come back. If it no longer fits its machine, it moves."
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
  onSubmit: (body: { to?: string | undefined }) => void;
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
        <div className="text-[12.5px] text-ink-2">
          Now on <span className="font-mono text-ink">{box.machine || box.worker || "this machine"}</span>.
        </div>
        <div>
          <label className={labelCls}>Destination</label>
          <PixelSelect
            ariaLabel="Destination"
            value={to}
            onChange={setTo}
            icon={<Server />}
            options={[
              { value: "", label: "Any machine with room (scheduler picks)" },
              ...others.map((w) => ({
                value: w.name || w.id,
                label: `${w.name || w.id}${w.class ? ` · ${w.class}` : ""}${!w.online ? " · offline" : ""}`,
                disabled: !w.online,
              })),
            ]}
          />
        </div>
        <p className="text-[12px] text-ink-2">
          Same snapshot class: a warm move, processes and all. Another class: a cold move; the disk moves, agents resume
          their sessions when you open them, and shells and commands don't come back. A move waits while no machine has room.
        </p>
        {others.length === 0 && (
          <div className="flex items-center gap-2 rounded-[2px] border border-line-2 px-3 py-2 text-[12px] text-ink-2">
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
  wt,
  onClose,
  onNotify,
  onOpenChanges,
}: {
  box: Box;
  /** A worktree folder (relative to /workspace) to open it from, not the main checkout. */
  wt?: string | undefined;
  onClose: () => void;
  onNotify: (msg: string) => void;
  /** Where to review the changes; absent when the dialog is already on the Git page. */
  onOpenChanges?: (() => void) | undefined;
}) {
  // What would stop the pull request, checked up front: uncommitted work, or
  // being on the default branch. Asleep boxes are checked when they wake.
  const [git, setGit] = useState<GitStatus | null>(null);
  const repo = useMemo<GitRepo>(() => (wt ? { box: box.id, wt } : box.id), [box.id, wt]);
  useEffect(() => {
    if (box.state !== "running") return;
    api
      .gitStatus(repo)
      .then(setGit)
      .catch(() => setGit(null));
  }, [repo, box.state]);
  const dirty = git ? git.files.length : 0;
  const onDefault = !!git?.branch && git.branch === (git.base || box.base);
  const [base, setBase] = useState(box.base ?? "");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [draft, setDraft] = useState(false);
  const { busy, error, setError, run } = useAction();
  const [url, setUrl] = useState<string | null>(null);
  const [commits, setCommits] = useState<string[] | null>(null);
  const edited = useRef(false);

  // Pre-fill the title and description from the commits the pull request would
  // hold (as gh --fill does), until the user types in either.
  const loadDraft = (forBase: string) => {
    if (box.state !== "running") return;
    api
      .gitPRDraft(repo, forBase.trim() || undefined)
      .then((d) => {
        setCommits(d.commits);
        if (!edited.current) {
          setTitle(d.title);
          setBody(d.body);
        }
      })
      .catch(() => setCommits(null));
  };
  // Read through a ref so the effect runs on repo changes only, as before.
  const draftLoad = useRef({ load: loadDraft, base: box.base });
  draftLoad.current = { load: loadDraft, base: box.base };
  useEffect(() => {
    draftLoad.current.load(draftLoad.current.base ?? "");
  }, [repo]);

  const submit = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    if (!title.trim() && body.trim()) {
      setError("Add a title, or clear the description to let gh write both from the commits.");
      return;
    }
    await run("Failed to open pull request", async () => {
      const res = await api.openPR(
        repo,
        { base: base.trim() || undefined, title: title.trim() || undefined, body, draft },
        box.state !== "running",
      );
      if (res.url) {
        setUrl(res.url);
        onNotify("Pull request opened");
      } else {
        setError(res.stdout || "gh finished without printing a pull request URL.");
      }
    });
  };

  if (url) {
    return (
      <ModalFrame title="Pull request opened" onClose={onClose}>
        <div className="space-y-4">
          <a
            href={url}
            target="_blank"
            rel="noopener noreferrer"
            className="flex items-center gap-2 break-all font-mono text-[12.5px] text-accent-ink hover:underline"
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
      <form onSubmit={(e) => void submit(e)} className="space-y-4">
        <ErrorNote msg={error} />
        <WakeNote box={box} />
        {(dirty > 0 || onDefault || git?.detached) && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-[2px] border border-line-2 bg-surface-2 px-3 py-2 text-[12px] text-ink">
            <span>
              {git?.detached
                ? "HEAD is detached; create a branch first."
                : onDefault
                  ? `The box is on ${git.branch}, the default branch; a pull request needs its own branch.`
                  : `${dirty} uncommitted file${dirty === 1 ? "" : "s"}; commit them (or discard) first.`}
            </span>
            {onOpenChanges ? (
              <button type="button" onClick={onOpenChanges} className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover">
                Review changes
              </button>
            ) : (
              <button type="button" onClick={onClose} className="h-11 rounded-[2px] border border-line-2 bg-bg px-4 text-[13px] text-ink hover:border-line-strong">
                Back to Git
              </button>
            )}
          </div>
        )}
        <div className="text-[12px] text-ink-2">
          Pushes <span className="font-mono text-ink">{git?.branch || box.branch || "the box's branch"}</span> (never forced) and runs{" "}
          <span className="font-mono">gh pr create</span> in the box.
        </div>
        <div className="grid grid-cols-[1fr_auto] items-end gap-3">
          <div>
            <label className={labelCls}>Base branch</label>
            <input
              value={base}
              onChange={(e) => setBase(e.target.value)}
              onBlur={() => loadDraft(base)}
              placeholder="main"
              className={inputCls}
            />
          </div>
          <label className="flex h-11 items-center gap-2 text-[13px] text-ink-2">
            <input type="checkbox" checked={draft} onChange={(e) => setDraft(e.target.checked)} />
            Draft
          </label>
        </div>
        <div>
          <label className={labelCls}>Title</label>
          <input
            value={title}
            onChange={(e) => {
              edited.current = true;
              setTitle(e.target.value);
            }}
            placeholder="empty: from the commits"
            className={inputCls}
          />
        </div>
        <div>
          <label className={labelCls}>Description</label>
          <textarea
            rows={8}
            value={body}
            onChange={(e) => {
              edited.current = true;
              setBody(e.target.value);
            }}
            placeholder="Markdown"
            className="w-full resize-y rounded-[2px] border border-line-2 bg-bg p-2.5 font-mono text-[12px] text-ink placeholder-ink-3"
          />
          {commits && (
            <div className="mt-1 text-[11.5px] text-ink-3">
              {commits.length === 0
                ? `No commits ahead of ${base || "the base"} yet.`
                : `Drafted from ${commits.length} commit${commits.length === 1 ? "" : "s"} ahead of ${base || "the base"}.`}
            </div>
          )}
        </div>
        <div className="flex justify-end gap-2 pt-1">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button type="submit" disabled={busy || dirty > 0 || onDefault || !!git?.detached} className={primaryBtn}>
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
  /** Set for a detached run: its ID, and where it is. */
  id?: string;
  status?: DetachedCommand["status"];
  note?: string;
}

const savedKey = (box: string) => `hutch.commands.${box}`;
type SavedRun = { id: string; command: string; dir: string };

/** Detached runs the drawer started, so a reopened drawer can read them again. */
function loadSaved(box: string): SavedRun[] {
  try {
    const v: unknown = JSON.parse(localStorage.getItem(savedKey(box)) ?? "[]");
    return Array.isArray(v) ? (v as SavedRun[]) : [];
  } catch {
    return [];
  }
}

function saveRuns(box: string, runs: SavedRun[]) {
  try {
    localStorage.setItem(savedKey(box), JSON.stringify(runs.slice(-10)));
  } catch {
    // storage unavailable: the run is still on screen
  }
}

function detachedRun(c: DetachedCommand, command: string, dir: string, ms = 0): ExecRun {
  const note = c.status === "failed" ? c.error : c.truncated ? "output truncated at 1 MiB" : undefined;
  return {
    command, dir, ms, id: c.id, status: c.status, exit_code: c.exit_code, stdout: c.stdout, stderr: c.stderr,
    timed_out: c.status === "timed_out", ...(note ? { note } : {}),
  };
}

function runLabel(r: ExecRun): string {
  if (r.id) {
    const state = r.status === "exited" ? `exit ${r.exit_code}` : r.status === "timed_out" ? "timed out" : (r.status ?? "");
    return `${r.id} · ${state}`;
  }
  return `${r.timed_out ? "timed out" : `exit ${r.exit_code}`} · ${r.ms} ms`;
}

/** KEY=VALUE per line; a line without = is an error. */
function parseEnv(text: string): Record<string, string> {
  const env: Record<string, string> = {};
  for (const line of text.split("\n")) {
    if (!line.trim()) continue;
    const i = line.indexOf("=");
    if (i < 1) throw new Error(`Environment line "${line.trim()}" is not KEY=VALUE`);
    env[line.slice(0, i).trim()] = line.slice(i + 1);
  }
  return env;
}

export function ExecDrawer({ box, onClose }: { box: Box; onClose: () => void }) {
  const [command, setCommand] = useState("");
  const [dir, setDir] = useState("/workspace");
  const [asRoot, setAsRoot] = useState(false);
  const [timeout, setTimeoutSecs] = useState("");
  const [envText, setEnvText] = useState("");
  const [detach, setDetach] = useState(false);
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
  // Detached runs from an earlier visit: read them again.
  useEffect(() => {
    const saved = loadSaved(box.id);
    if (saved.length === 0) return;
    let live = true;
    void Promise.all(
      saved.map((r) =>
        api.getCommand(box.id, r.id).then(
          (c) => detachedRun(c, r.command, r.dir),
          () => null, // gone: hutchd restarted, or newer commands pushed it out
        ),
      ),
    ).then((found) => {
      if (!live) return;
      const kept = found.filter((r): r is ExecRun => r !== null);
      saveRuns(box.id, kept.map((r) => ({ id: r.id ?? "", command: r.command, dir: r.dir })));
      setRuns((prev) => [...kept, ...prev]);
    });
    return () => {
      live = false;
    };
  }, [box.id]);
  // Running ones are read again until they end.
  const pending = runs.filter((r) => r.status === "running").map((r) => r.id).join(",");
  useEffect(() => {
    if (!pending) return;
    const t = setInterval(() => {
      for (const id of pending.split(",")) {
        api.getCommand(box.id, id).then(
          (c) => setRuns((prev) => prev.map((r) => (r.id === id ? detachedRun(c, r.command, r.dir, r.ms) : r))),
          () => undefined,
        );
      }
    }, 2000);
    return () => clearInterval(t);
  }, [pending, box.id]);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") onClose();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const run = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    const cmd = command.trim();
    if (!cmd || busy) return;
    setBusy(true);
    setError(null);
    const started = performance.now();
    try {
      const secs = timeout.trim() ? Number(timeout) : undefined;
      if (secs !== undefined && (!Number.isInteger(secs) || secs < 1 || secs > 3600)) {
        throw new Error("Timeout is a whole number of seconds, 1 to 3600 (default 300).");
      }
      const body = {
        command: cmd,
        dir: dir.trim() || undefined,
        user: asRoot ? "root" : "dev",
        env: parseEnv(envText),
        timeout: secs,
      };
      if (detach) {
        const c = await api.detachBox(box.id, body, box.state !== "running");
        saveRuns(box.id, [...loadSaved(box.id), { id: c.id, command: cmd, dir: dir.trim() }]);
        setRuns((prev) => [...prev, detachedRun(c, cmd, dir.trim())]);
      } else {
        const res = await api.execBox(box.id, body, box.state !== "running");
        setRuns((prev) => [...prev, { ...res, command: cmd, dir: dir.trim(), ms: Math.round(performance.now() - started) }]);
      }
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
      setCommand(history[next] ?? "");
    } else if (e.key === "ArrowDown" && histIdx >= 0) {
      e.preventDefault();
      const next = histIdx + 1;
      if (next >= history.length) {
        setHistIdx(-1);
        setCommand("");
      } else {
        setHistIdx(next);
        setCommand(history[next] ?? "");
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
            <h2 className="text-[13px] font-semibold text-ink">Run a command</h2>
            <div className="font-mono text-[11.5px] text-ink-3">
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
            <div className="text-[12.5px] text-ink-3">
              Runs with <span className="font-mono">sh -lc</span>; stdout, stderr and the exit code come back when it
              finishes. A command is killed after its timeout (default 300 s, at most 3600). A detached run returns at
              once and keeps its output, which you can read again here later. Environment values are sent with the
              command and never stored. For interactive programs open a terminal instead.
            </div>
          )}
          {runs.map((r, i) => (
            <div key={i} className="rounded-[2px] border border-line bg-surface">
              <div className="flex items-center justify-between gap-3 border-b border-line px-3.5 py-2 font-mono text-[11.5px]">
                <span className="min-w-0 truncate text-ink">
                  <span className="text-ink-3">{r.dir || "~"} $</span> {r.command}
                </span>
                <span className={`shrink-0 ${r.status === "running" ? "text-ink-3" : r.exit_code === 0 && !r.timed_out && r.status !== "failed" ? "text-ok" : "text-err"}`}>
                  {runLabel(r)}
                </span>
              </div>
              <pre className="max-h-[50vh] overflow-auto p-3.5 font-mono text-[11.5px] leading-5 whitespace-pre-wrap break-words">
                {r.stdout && <span className="text-ink">{r.stdout}</span>}
                {r.stderr && <span className="text-warn">{r.stderr}</span>}
                {!r.stdout && !r.stderr && !r.note && <span className="text-ink-3">(no output)</span>}
                {r.note && <span className="text-ink-3">{"\n"}{r.note}</span>}
              </pre>
            </div>
          ))}
          <ErrorNote msg={error} />
          <div ref={endRef} />
        </div>
        <form onSubmit={(e) => void run(e)} className="space-y-2 border-t border-line p-3.5">
          {box.state !== "running" && <WakeNote box={box} />}
          <div className="flex flex-wrap items-center gap-2">
            <input
              value={dir}
              onChange={(e) => setDir(e.target.value)}
              aria-label="Working directory"
              className="h-11 w-[180px] rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink"
            />
            <label className="flex items-center gap-1.5 text-[12px] text-ink-2">
              <input type="checkbox" checked={asRoot} onChange={(e) => setAsRoot(e.target.checked)} />
              root
            </label>
            <input
              value={timeout}
              onChange={(e) => setTimeoutSecs(e.target.value)}
              inputMode="numeric"
              placeholder="timeout s"
              aria-label="Timeout in seconds"
              className="h-11 w-[110px] rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
            />
            <label className="flex items-center gap-1.5 text-[12px] text-ink-2">
              <input type="checkbox" checked={detach} onChange={(e) => setDetach(e.target.checked)} />
              detach
            </label>
          </div>
          <textarea
            value={envText}
            onChange={(e) => setEnvText(e.target.value)}
            aria-label="Environment, one KEY=VALUE per line"
            placeholder={"Environment, one KEY=VALUE per line (not stored)"}
            rows={2}
            autoCapitalize="off"
            autoCorrect="off"
            spellCheck={false}
            className="w-full rounded-[2px] border border-line-2 bg-bg px-3.5 py-2 font-mono text-[12.5px] text-ink placeholder-ink-3"
          />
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
              className="h-11 flex-1 rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
            />
            <button
              type="submit"
              disabled={busy || !command.trim()}
              className={`${primaryBtn} inline-flex items-center gap-2`}
            >
              {busy && <Spinner className="text-current" />}
              {busy ? "Running..." : "Run"}
            </button>
          </div>
        </form>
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
          className="min-h-[44px] flex-1 resize-y rounded-[2px] border border-line-2 bg-bg p-2.5 text-[12.5px] text-ink placeholder-ink-3"
        />
        <button
          type="button"
          disabled={busy || !msg.trim()}
          onClick={() => void send()}
          className="inline-flex items-center gap-1.5 self-end rounded-[2px] bg-cta px-3 py-2 text-[12px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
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
