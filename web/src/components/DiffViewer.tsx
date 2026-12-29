import { useEffect, useMemo, useState, type ReactNode } from "react";
import { PixelChevronRight as ChevronRight } from "./PixelIcons";
import { api, type GitRepo } from "../lib/api";
import { buildPatch, parseDiff, splitRows, type DiffFile, type DiffHunk, type DiffLine } from "../lib/diff";
import { guessState, highlightLines, langFor, TOKEN_CLASS, type Token } from "../lib/highlight";

export type DiffLayout = "unified" | "split";

const LAYOUT_KEY = "hutch.diffLayout";

function storedLayout(): DiffLayout {
  try {
    return localStorage.getItem(LAYOUT_KEY) === "split" ? "split" : "unified";
  } catch {
    return "unified";
  }
}

/** One version of a file: a rev the git endpoints take (HEAD, index, worktree, a commit...) and its path there. */
interface VersionRef {
  rev: string;
  path: string;
}

export interface FileVersions {
  before?: VersionRef | undefined;
  after?: VersionRef | undefined;
}

/**
 * Partial staging: which diff this is, and how to apply a patch built from it.
 * "unstaged" offers Stage and Discard; "staged" offers Unstage.
 */
export interface Staging {
  kind: "unstaged" | "staged";
  apply: (patch: string, target: "index" | "worktree", reverse: boolean, done: string) => Promise<boolean>;
}

const IMAGE = /\.(png|jpe?g|gif|webp|avif|bmp|ico|svg)$/i;
// Whole-file colouring fetches two versions per file; past this, hunks are coloured on their own.
const MAX_COLOURED_FILES = 30;
// Big diffs render in part, so a phone isn't handed hundreds of thousands of
// elements: files open until this many lines are shown, the rest start folded.
const OPEN_LINE_BUDGET = 2500;
// And one long file shows this many lines until asked for the rest.
const FILE_LINE_CAP = 1000;

type TextCache = Map<string, Promise<string | null>>;

/**
 * A unified diff as files and hunks: unified or side-by-side, word-level
 * marks inside changed lines, syntax colours from whole files, before/after
 * previews for images, and (with staging) hunk and line staging.
 */
export function DiffViewer({
  title,
  actions,
  text,
  truncated,
  repo,
  versions,
  staging,
  onFileAction,
}: {
  /** What the diff is of, before its counts, and buttons beside the layout switch. */
  title?: string | undefined;
  actions?: ReactNode;
  text: string;
  truncated?: boolean | undefined;
  /** With versions: where to read whole files and images from. */
  repo?: GitRepo | undefined;
  versions?: ((file: DiffFile) => FileVersions | null) | undefined;
  staging?: Staging | undefined;
  /** Open a file's blame or history (offered on each file's header when set). */
  onFileAction?: ((path: string, view: "blame" | "history") => void) | undefined;
}) {
  const parsed = useMemo(() => parseDiff(text), [text]);
  // Fetched file versions belong to this diff; a new diff reads them again.
  const [cacheFor, setCacheFor] = useState<{ text: string; repo: GitRepo | undefined; cache: TextCache }>(() => ({
    text,
    repo,
    cache: new Map(),
  }));
  if (cacheFor.text !== text || cacheFor.repo !== repo) setCacheFor({ text, repo, cache: new Map() });
  const cache = cacheFor.cache;
  const [layout, setLayoutState] = useState<DiffLayout>(storedLayout);
  const [collapsed, setCollapsed] = useState<Record<string, boolean>>({});
  const setLayout = (l: DiffLayout) => {
    setLayoutState(l);
    try {
      localStorage.setItem(LAYOUT_KEY, l);
    } catch {
      // Private windows may refuse storage; the choice just isn't remembered.
    }
  };

  // Files past the line budget start folded; a click opens any of them.
  const autoFolded = useMemo(() => {
    const folded = new Set<number>();
    let shown = 0;
    parsed.files.forEach((f, i) => {
      const lines = f.hunks.reduce((n, h) => n + h.lines.length, 0);
      if (shown >= OPEN_LINE_BUDGET) folded.add(i);
      shown += Math.min(lines, FILE_LINE_CAP);
    });
    return folded;
  }, [parsed]);

  const added = parsed.files.reduce((s, f) => s + f.added, 0);
  const removed = parsed.files.reduce((s, f) => s + f.removed, 0);
  const colourWhole = !!repo && !!versions && parsed.files.length <= MAX_COLOURED_FILES;

  return (
    <div className="min-h-0 flex-1 overflow-auto font-mono text-ui-meta leading-5">
      <div className="sticky top-0 z-20 flex h-10 items-center justify-between gap-3 border-b-2 border-bg bg-surface px-3">
        <span className="min-w-0 truncate text-ui-meta text-ink-3">
          {title && <span className="mr-3 text-ink">{title}</span>}
          {parsed.files.length} file{parsed.files.length === 1 ? "" : "s"} · <span className="text-[var(--add-text)]">+{added}</span>{" "}
          <span className="text-[var(--del-text)]">−{removed}</span>
          {truncated && <span className="ml-2 font-sans text-warn">· cut at 2 MB; open a file for its own diff</span>}
          {staging && <span className="ml-2 hidden font-sans xl:inline">· click changed lines to pick them, shift-click for a range</span>}
        </span>
        <div className="flex shrink-0 items-center gap-3 font-sans text-ui-meta">
        {actions}
        <div role="radiogroup" aria-label="Diff layout" className="inline-flex shrink-0 overflow-hidden rounded-[2px] border border-line-2 font-sans">
          {(["unified", "split"] as const).map((l) => (
            <button
              key={l}
              type="button"
              role="radio"
              aria-checked={layout === l}
              onClick={() => setLayout(l)}
              className={`h-7 px-2.5 text-ui-meta ${layout === l ? "bg-accent-bg text-ink" : "text-ink-2 hover:text-ink"}`}
            >
              {l === "unified" ? "Unified" : "Split"}
            </button>
          ))}
        </div>
        </div>
      </div>
      {autoFolded.size > 0 && (
        <div className="border-b border-line bg-surface-2 px-3 py-1.5 font-sans text-ui-meta text-ink-2">
          A big diff: the first files are open, the other {autoFolded.size} are folded. Click a file to open it.
        </div>
      )}
      {parsed.preamble.trim() && (
        <pre className="border-b border-line px-3 py-2 whitespace-pre text-ink-2">{parsed.preamble}</pre>
      )}
      {parsed.files.map((f, idx) => {
        const key = `${idx}:${f.newPath || f.oldPath}`;
        const isCollapsed = collapsed[key] ?? autoFolded.has(idx);
        return (
          <section key={key} className="border-b border-line last:border-b-0">
            <button
              type="button"
              onClick={() => setCollapsed((c) => ({ ...c, [key]: !(c[key] ?? autoFolded.has(idx)) }))}
              className="sticky top-10 z-10 flex w-full items-center gap-2 border-b border-line bg-surface-2 px-3 py-1.5 text-left font-sans"
            >
              <ChevronRight className={`h-5 w-5 shrink-0 text-ink-3 transition-transform ${isCollapsed ? "" : "rotate-90"}`} />
              <span className="min-w-0 flex-1 truncate font-mono text-ui-meta text-ink">
                {f.status === "renamed" ? `${f.oldPath} → ${f.newPath}` : f.newPath || f.oldPath}
              </span>
              {f.status !== "modified" && (
                <span className="shrink-0 rounded-[2px] border border-line-2 px-1.5 text-ui-caption text-ink-2">{f.status}</span>
              )}
              {onFileAction && f.status !== "deleted" && (
                <span className="flex shrink-0 gap-3" onClick={(e) => e.stopPropagation()}>
                  {(["blame", "history"] as const).map((v) => (
                    <span
                      key={v}
                      role="button"
                      tabIndex={0}
                      onClick={() => onFileAction(f.newPath || f.oldPath, v)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" || e.key === " ") {
                          e.preventDefault();
                          onFileAction(f.newPath || f.oldPath, v);
                        }
                      }}
                      className="text-ui-caption text-ink-2 hover:text-ink"
                    >
                      {v === "blame" ? "Blame" : "History"}
                    </span>
                  ))}
                </span>
              )}
              <span className="shrink-0 font-mono text-ui-meta">
                <span className="text-[var(--add-text)]">+{f.added}</span> <span className="text-[var(--del-text)]">−{f.removed}</span>
              </span>
            </button>
            {!isCollapsed && (
              <FileBody
                file={f}
                layout={layout}
                repo={repo}
                versions={versions?.(f) ?? null}
                colourWhole={colourWhole}
                cache={cache}
                staging={staging}
              />
            )}
          </section>
        );
      })}
      {truncated && <div className="px-3 py-2 font-sans text-warn">Diff cut at 2 MB.</div>}
    </div>
  );
}

function readVersion(cache: TextCache, repo: GitRepo, v: VersionRef): Promise<string | null> {
  const key = `${v.rev}\x00${v.path}`;
  let p = cache.get(key);
  if (!p) {
    p = api
      .gitText(repo, v.rev, v.path)
      .then((r) => (typeof r.content === "string" ? r.content : null))
      .catch(() => null);
    cache.set(key, p);
  }
  return p;
}

/** Lines of a file version, without the carriage returns a CRLF file carries. */
const splitLines = (content: string) => content.replace(/\n$/, "").split("\n").map((l) => l.replace(/\r$/, ""));

/**
 * Colours for every line of a file's diff: from the whole old and new files
 * when they load (so comments and strings that span lines are right), and
 * meanwhile from each hunk's lines read in order on each side.
 */
function versionRef(rev: string | undefined, path: string | undefined): VersionRef | undefined {
  return rev === undefined || path === undefined ? undefined : { rev, path };
}

function useLineTokens(file: DiffFile, repo: GitRepo | undefined, versions: FileVersions | null, colourWhole: boolean, cache: TextCache) {
  const lang = useMemo(() => langFor(file.newPath || file.oldPath), [file.newPath, file.oldPath]);
  const [whole, setWhole] = useState<{ old: { lines: string[]; tokens: Token[][] } | undefined; new: { lines: string[]; tokens: Token[][] } | undefined } | null>(null);
  // The parent builds a new versions object each render, so the effect keys on its fields.
  const hasVersions = versions !== null;
  const beforeRev = versions?.before?.rev;
  const beforePath = versions?.before?.path;
  const afterRev = versions?.after?.rev;
  const afterPath = versions?.after?.path;

  useEffect(() => {
    setWhole(null);
    if (!lang || !colourWhole || !repo || !hasVersions || file.binary) return;
    let cancelled = false;
    const side = async (v?: VersionRef) => {
      if (!v) return undefined;
      const content = await readVersion(cache, repo, v);
      if (content === null) return undefined;
      const lines = splitLines(content);
      return { lines, tokens: highlightLines(lines, lang) };
    };
    void Promise.all([
      side(file.status === "added" ? undefined : versionRef(beforeRev, beforePath)),
      side(file.status === "deleted" ? undefined : versionRef(afterRev, afterPath)),
    ]).then(([o, n]) => {
      if (!cancelled) setWhole({ old: o, new: n });
    });
    return () => {
      cancelled = true;
    };
  }, [file, lang, repo, hasVersions, beforeRev, beforePath, afterRev, afterPath, colourWhole, cache]);

  // Per hunk, each side's lines in order: carries comments and strings that start inside the hunk.
  const byHunk = useMemo(
    () =>
      file.hunks.map((h) => {
        const oldLines = h.lines.filter((l) => l.kind === "ctx" || l.kind === "del");
        const newLines = h.lines.filter((l) => l.kind === "ctx" || l.kind === "add");
        const ot = highlightLines(oldLines.map((l) => l.text), lang, guessState(oldLines[0]?.text ?? "", lang));
        const nt = highlightLines(newLines.map((l) => l.text), lang, guessState(newLines[0]?.text ?? "", lang));
        const m = new Map<DiffLine, Token[]>();
        oldLines.forEach((l, i) => m.set(l, ot[i] ?? []));
        newLines.forEach((l, i) => m.set(l, nt[i] ?? []));
        return m;
      }),
    [file, lang],
  );

  return (hunk: number, line: DiffLine): Token[] => {
    const fromWhole = (side?: { lines: string[]; tokens: Token[][] }, no?: number) =>
      side && no && side.lines[no - 1] === line.text ? side.tokens[no - 1] : undefined;
    const t = line.kind === "del" ? fromWhole(whole?.old, line.oldNo) : fromWhole(whole?.new, line.newNo) ?? fromWhole(whole?.old, line.oldNo);
    return t ?? byHunk[hunk]?.get(line) ?? [];
  };
}

function FileBody({
  file,
  layout,
  repo,
  versions,
  colourWhole,
  cache,
  staging,
}: {
  file: DiffFile;
  layout: DiffLayout;
  repo?: GitRepo | undefined;
  versions: FileVersions | null;
  colourWhole: boolean;
  cache: TextCache;
  staging?: Staging | undefined;
}) {
  const tokensFor = useLineTokens(file, repo, versions, colourWhole, cache);
  // Picked lines per hunk, cleared whenever the diff changes.
  const [picked, setPicked] = useState<Partial<Record<number, Set<number>>>>({});
  const [anchor, setAnchor] = useState<{ hunk: number; line: number } | null>(null);
  const [busy, setBusy] = useState(false);
  const [showAll, setShowAll] = useState(false);
  useEffect(() => {
    setPicked({});
    setAnchor(null);
    setShowAll(false);
  }, [file]);
  const totalLines = file.hunks.reduce((n, h) => n + h.lines.length, 0);
  // Lines still allowed before the cap, counted down as hunks render.
  let budget = showAll ? Infinity : FILE_LINE_CAP;

  const path = file.newPath || file.oldPath;
  if (file.binary || (file.hunks.length === 0 && IMAGE.test(path))) {
    if (repo && versions && IMAGE.test(path)) return <ImageCompare file={file} repo={repo} versions={versions} />;
    return <div className="px-3 py-3 font-sans text-ui-meta text-ink-3">Binary file; not shown.</div>;
  }
  if (file.hunks.length === 0) {
    return <div className="px-3 py-3 font-sans text-ui-meta text-ink-3">No content changes (a rename or mode change).</div>;
  }
  // Partial staging works on changed lines of a file that exists on both sides.
  const canStage = !!staging && file.status === "modified";
  const canPick = canStage;

  const toggle = (hunk: number, line: number, range: boolean) => {
    setPicked((prev) => {
      const cur = new Set(prev[hunk] ?? []);
      const lines = file.hunks[hunk]?.lines ?? [];
      const changed = (i: number) => lines[i]?.kind === "add" || lines[i]?.kind === "del";
      if (range && anchor && anchor.hunk === hunk) {
        const [a, b] = anchor.line < line ? [anchor.line, line] : [line, anchor.line];
        for (let i = a; i <= b; i++) if (changed(i)) cur.add(i);
      } else if (cur.has(line)) {
        cur.delete(line);
      } else {
        cur.add(line);
      }
      return { ...prev, [hunk]: cur };
    });
    setAnchor({ hunk, line });
  };

  const act = async (hunk: DiffHunk, hi: number, op: "stage" | "unstage" | "discard") => {
    if (!staging) return;
    const sel = picked[hi]?.size ? picked[hi] : null;
    const reverse = op !== "stage";
    const patch = buildPatch(file, hunk, sel, reverse);
    if (!patch) return;
    const what = sel ? `${sel.size} line${sel.size === 1 ? "" : "s"}` : "this hunk";
    if (op === "discard" && !window.confirm(`Discard ${what} in ${path}? The change is deleted from the file.`)) return;
    setBusy(true);
    try {
      const done = { stage: "Staged", unstage: "Unstaged", discard: "Discarded" }[op];
      await staging.apply(patch, op === "discard" ? "worktree" : "index", reverse, `${done} ${what}`);
    } finally {
      setBusy(false);
    }
  };

  // Unified scrolls sideways at its longest line; split fits the pane and wraps.
  return (
    <div className={layout === "unified" ? "w-max min-w-full" : "w-full"}>
      {file.hunks.map((h, hi) => {
        if (budget <= 0) return null;
        const visible = Math.min(h.lines.length, budget);
        budget -= h.lines.length;
        const lines = visible < h.lines.length ? h.lines.slice(0, visible) : h.lines;
        const n = picked[hi]?.size ?? 0;
        const label = n ? `${n} line${n === 1 ? "" : "s"}` : "hunk";
        return (
          <div key={hi}>
            <div className="flex items-center gap-3 bg-[var(--hunk-bg)] px-3 text-[var(--hunk-text)]">
              <span className="min-w-0 flex-1 truncate">{h.header}</span>
              {staging && canStage && (
                <span className="sticky right-2 flex shrink-0 gap-1 py-0.5 font-sans">
                  {n > 0 && (
                    <button
                      type="button"
                      onClick={() => setPicked((p) => ({ ...p, [hi]: new Set() }))}
                      className="h-6 rounded-[2px] px-1.5 text-ui-meta text-ink-2 hover:text-ink"
                    >
                      Clear
                    </button>
                  )}
                  {staging.kind === "unstaged" ? (
                    <>
                      <HunkButton disabled={busy} danger onClick={() => void act(h, hi, "discard")}>
                        Discard {label}
                      </HunkButton>
                      <HunkButton disabled={busy} onClick={() => void act(h, hi, "stage")}>
                        Stage {label}
                      </HunkButton>
                    </>
                  ) : (
                    <HunkButton disabled={busy} onClick={() => void act(h, hi, "unstage")}>
                      Unstage {label}
                    </HunkButton>
                  )}
                </span>
              )}
            </div>
            {layout === "unified"
              ? lines.map((l, li) => (
                  <UnifiedRow
                    key={li}
                    line={l}
                    tokens={tokensFor(hi, l)}
                    picked={!!picked[hi]?.has(li)}
                    onPick={canPick && (l.kind === "add" || l.kind === "del") ? (range) => toggle(hi, li, range) : undefined}
                  />
                ))
              : splitRows(lines).map((r, ri) => {
                  const pick = (idx?: number, l?: DiffLine) =>
                    canPick && idx !== undefined && l && (l.kind === "add" || l.kind === "del")
                      ? (range: boolean) => toggle(hi, idx, range)
                      : undefined;
                  return (
                    <SplitRow
                      key={ri}
                      left={r.left}
                      right={r.right}
                      leftTokens={r.left ? tokensFor(hi, r.left) : []}
                      rightTokens={r.right ? tokensFor(hi, r.right) : []}
                      leftPicked={r.leftIndex !== undefined && !!picked[hi]?.has(r.leftIndex)}
                      rightPicked={r.rightIndex !== undefined && !!picked[hi]?.has(r.rightIndex)}
                      onPickLeft={pick(r.leftIndex, r.left)}
                      onPickRight={pick(r.rightIndex, r.right)}
                    />
                  );
                })}
          </div>
        );
      })}
      {!showAll && totalLines > FILE_LINE_CAP && (
        <button
          type="button"
          onClick={() => setShowAll(true)}
          className="sticky left-0 block w-full max-w-full border-t border-line bg-surface-2 px-3 py-2 text-left font-sans text-ui-meta text-ink-2 hover:text-ink"
        >
          Showing {FILE_LINE_CAP.toLocaleString()} of {totalLines.toLocaleString()} lines. Show all
        </button>
      )}
    </div>
  );
}

function HunkButton({ children, onClick, disabled, danger }: { children: React.ReactNode; onClick: () => void; disabled?: boolean | undefined; danger?: boolean | undefined }) {
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={`h-6 rounded-[2px] border bg-bg px-2 text-ui-meta disabled:opacity-45 ${
        danger ? "border-line-2 text-ink-2 hover:border-err-line hover:text-err" : "border-line-2 text-ink hover:border-line-strong"
      }`}
    >
      {children}
    </button>
  );
}

const ROW_BG: Record<string, string> = {
  add: "bg-[var(--add-bg)]",
  del: "bg-[var(--del-bg)]",
  ctx: "",
  note: "",
};

function UnifiedRow({
  line,
  tokens,
  picked,
  onPick,
}: {
  line: DiffLine;
  tokens: Token[];
  picked: boolean;
  onPick?: ((range: boolean) => void) | undefined;
}) {
  if (line.kind === "note") {
    return <div className="pl-28 text-ink-3 italic">{line.text}</div>;
  }
  const mark = line.kind === "add" ? "+" : line.kind === "del" ? "−" : " ";
  return (
    <div
      onClick={onPick ? (e) => onPick(e.shiftKey) : undefined}
      role={onPick ? "checkbox" : undefined}
      aria-checked={onPick ? picked : undefined}
      className={`flex ${ROW_BG[line.kind]} ${onPick ? "cursor-pointer" : ""} ${picked ? "shadow-[inset_3px_0_0_var(--color-accent)] brightness-125" : ""}`}
    >
      <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{line.oldNo ?? ""}</span>
      <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{line.newNo ?? ""}</span>
      <span
        className={`w-4 shrink-0 select-none ${line.kind === "add" ? "text-[var(--add-text)]" : line.kind === "del" ? "text-[var(--del-text)]" : ""}`}
      >
        {mark}
      </span>
      <span className="pr-4 whitespace-pre">
        <Code line={line} tokens={tokens} />
      </span>
    </div>
  );
}

function SplitRow({
  left,
  right,
  leftTokens,
  rightTokens,
  leftPicked,
  rightPicked,
  onPickLeft,
  onPickRight,
}: {
  left?: DiffLine | undefined;
  right?: DiffLine | undefined;
  leftTokens: Token[];
  rightTokens: Token[];
  leftPicked: boolean;
  rightPicked: boolean;
  onPickLeft?: ((range: boolean) => void) | undefined;
  onPickRight?: ((range: boolean) => void) | undefined;
}) {
  const side = (l: DiffLine | undefined, which: "old" | "new", tokens: Token[], picked: boolean, onPick?: (range: boolean) => void) => {
    if (!l) return <div className="flex min-w-0 bg-surface-2/40" />;
    if (l.kind === "note") return <div className="flex min-w-0 pl-12 text-ink-3 italic">{l.text}</div>;
    return (
      <div
        onClick={onPick ? (e) => onPick(e.shiftKey) : undefined}
        role={onPick ? "checkbox" : undefined}
        aria-checked={onPick ? picked : undefined}
        className={`flex min-w-0 ${ROW_BG[l.kind]} ${onPick ? "cursor-pointer" : ""} ${picked ? "shadow-[inset_3px_0_0_var(--color-accent)] brightness-125" : ""}`}
      >
        <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{which === "old" ? l.oldNo : l.newNo}</span>
        <span className="min-w-0 flex-1 pr-3 whitespace-pre-wrap [overflow-wrap:anywhere]">
          <Code line={l} tokens={tokens} />
        </span>
      </div>
    );
  };
  return (
    <div className="grid w-full grid-cols-2 divide-x divide-line">
      {side(left, "old", leftTokens, leftPicked, onPickLeft)}
      {side(right, "new", rightTokens, rightPicked, onPickRight)}
    </div>
  );
}

/** A line's text with syntax colours and, inside changed lines, the changed words marked. */
function Code({ line, tokens }: { line: DiffLine; tokens: Token[] }) {
  const text = line.text;
  if (!text) return <>{" "}</>;
  const changed = line.changed ?? [];
  const cuts = new Set<number>([0, text.length]);
  for (const t of tokens) {
    cuts.add(Math.min(t.start, text.length));
    cuts.add(Math.min(t.end, text.length));
  }
  for (const [a, b] of changed) {
    cuts.add(a);
    cuts.add(b);
  }
  const points = [...cuts].sort((a, b) => a - b);
  const tokenAt = (p: number): Token | undefined => tokens.find((t) => t.start <= p && p < t.end);
  const changedAt = (p: number) => changed.some(([a, b]) => a <= p && p < b);
  const wordBg = line.kind === "add" ? "bg-[var(--add-word)]" : "bg-[var(--del-word)]";
  const parts = [];
  for (let k = 0; k < points.length - 1; k++) {
    const a = points[k] ?? 0;
    const b = points[k + 1] ?? a;
    if (a === b) continue;
    const t = tokenAt(a);
    const cls = `${t ? TOKEN_CLASS[t.kind] : ""} ${changedAt(a) ? `${wordBg} rounded-[2px]` : ""}`.trim();
    parts.push(
      cls ? (
        <span key={a} className={cls}>
          {text.slice(a, b)}
        </span>
      ) : (
        text.slice(a, b)
      ),
    );
  }
  return <>{parts}</>;
}

function ImageCompare({ file, repo, versions }: { file: DiffFile; repo: GitRepo; versions: FileVersions }) {
  const url = (v?: VersionRef) => (v && v.path ? api.gitBlobURL(repo, v.rev, v.path) : undefined);
  const before = file.status === "added" ? undefined : url(versions.before);
  const after = file.status === "deleted" ? undefined : url(versions.after);
  const pane = (label: string, src?: string) => (
    <figure className="min-w-0 flex-1">
      <figcaption className="mb-1.5 font-sans text-ui-meta text-ink-3">{label}</figcaption>
      {src ? (
        <div className="flex min-h-[120px] items-center justify-center rounded-[2px] border border-line bg-[repeating-conic-gradient(var(--color-surface-2)_0%_25%,transparent_0%_50%)] bg-[length:16px_16px] p-2">
          <img src={src} alt={label} className="max-h-[360px] max-w-full object-contain" />
        </div>
      ) : (
        <div className="flex min-h-[120px] items-center justify-center rounded-[2px] border border-dashed border-line-2 font-sans text-ui-meta text-ink-3">
          none
        </div>
      )}
    </figure>
  );
  return (
    <div className="flex flex-col gap-4 p-4 font-sans sm:flex-row">
      {pane("Before", before)}
      {pane("After", after)}
    </div>
  );
}
