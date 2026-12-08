import { useMemo, useState } from "react";
import { PixelChevronRight as ChevronRight } from "./PixelIcons";
import { parseDiff, splitRows, type DiffFile, type DiffLine } from "../lib/diff";
import { highlight, langFor, TOKEN_CLASS, type Token } from "../lib/highlight";

export type DiffLayout = "unified" | "split";

const LAYOUT_KEY = "hutch.diffLayout";

function storedLayout(): DiffLayout {
  try {
    return localStorage.getItem(LAYOUT_KEY) === "split" ? "split" : "unified";
  } catch {
    return "unified";
  }
}

export interface ImagePair {
  before?: string;
  after?: string;
}

const IMAGE = /\.(png|jpe?g|gif|webp|avif|bmp|ico|svg)$/i;

/**
 * A unified diff as files and hunks: unified or side-by-side, word-level
 * marks inside changed lines, syntax colours, and before/after previews for
 * images when imagesFor can name the two versions.
 */
export function DiffViewer({
  text,
  truncated,
  imagesFor,
  onFileAction,
}: {
  text: string;
  truncated?: boolean;
  imagesFor?: (file: DiffFile) => ImagePair | null;
  /** Open a file's blame or history (offered on each file's header when set). */
  onFileAction?: (path: string, view: "blame" | "history") => void;
}) {
  const parsed = useMemo(() => parseDiff(text), [text]);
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

  const added = parsed.files.reduce((s, f) => s + f.added, 0);
  const removed = parsed.files.reduce((s, f) => s + f.removed, 0);

  return (
    <div className="min-h-0 flex-1 overflow-auto font-mono text-[12px] leading-5">
      <div className="sticky top-0 z-20 flex items-center justify-between gap-3 border-b border-line bg-surface px-3.5 py-1.5">
        <span className="text-[11.5px] text-ink-3">
          {parsed.files.length} file{parsed.files.length === 1 ? "" : "s"} · <span className="text-[var(--add-text)]">+{added}</span>{" "}
          <span className="text-[var(--del-text)]">−{removed}</span>
        </span>
        <div role="radiogroup" aria-label="Diff layout" className="inline-flex overflow-hidden rounded-[2px] border border-line-2 font-sans">
          {(["unified", "split"] as const).map((l) => (
            <button
              key={l}
              type="button"
              role="radio"
              aria-checked={layout === l}
              onClick={() => setLayout(l)}
              className={`h-7 px-2.5 text-[12px] ${layout === l ? "bg-accent-bg text-ink" : "text-ink-2 hover:text-ink"}`}
            >
              {l === "unified" ? "Unified" : "Split"}
            </button>
          ))}
        </div>
      </div>
      {parsed.preamble.trim() && (
        <pre className="border-b border-line px-4 py-2 whitespace-pre text-ink-2">{parsed.preamble}</pre>
      )}
      {parsed.files.map((f, idx) => {
        const key = `${idx}:${f.newPath || f.oldPath}`;
        const isCollapsed = collapsed[key];
        return (
          <section key={key} className="border-b border-line last:border-b-0">
            <button
              type="button"
              onClick={() => setCollapsed((c) => ({ ...c, [key]: !c[key] }))}
              className="sticky top-[41px] z-10 flex w-full items-center gap-2 border-b border-line bg-surface-2 px-3 py-1.5 text-left font-sans"
            >
              <ChevronRight className={`h-4 w-4 shrink-0 text-ink-3 transition-transform ${isCollapsed ? "" : "rotate-90"}`} />
              <span className="min-w-0 flex-1 truncate font-mono text-[12.5px] text-ink">
                {f.status === "renamed" ? `${f.oldPath} → ${f.newPath}` : f.newPath || f.oldPath}
              </span>
              {f.status !== "modified" && (
                <span className="shrink-0 rounded-[2px] border border-line-2 px-1.5 text-[11px] text-ink-2">{f.status}</span>
              )}
              {onFileAction && f.status !== "deleted" && (
                <span className="flex shrink-0 gap-1" onClick={(e) => e.stopPropagation()}>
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
                      className="rounded-[2px] border border-line-2 px-1.5 text-[11px] text-ink-2 hover:border-line-strong hover:text-ink"
                    >
                      {v === "blame" ? "Blame" : "History"}
                    </span>
                  ))}
                </span>
              )}
              <span className="shrink-0 font-mono text-[11.5px]">
                <span className="text-[var(--add-text)]">+{f.added}</span> <span className="text-[var(--del-text)]">−{f.removed}</span>
              </span>
            </button>
            {!isCollapsed && <FileBody file={f} layout={layout} images={imagesFor?.(f) ?? null} />}
          </section>
        );
      })}
      {truncated && <div className="px-4 py-2 font-sans text-warn">Diff cut at 2 MB.</div>}
    </div>
  );
}

function FileBody({ file, layout, images }: { file: DiffFile; layout: DiffLayout; images: ImagePair | null }) {
  const lang = useMemo(() => langFor(file.newPath || file.oldPath), [file.newPath, file.oldPath]);
  const path = file.newPath || file.oldPath;
  if (file.binary || (file.hunks.length === 0 && IMAGE.test(path))) {
    if (images && IMAGE.test(path)) return <ImageCompare file={file} images={images} />;
    return <div className="px-4 py-3 font-sans text-[12.5px] text-ink-3">Binary file; not shown.</div>;
  }
  if (file.hunks.length === 0) {
    return <div className="px-4 py-3 font-sans text-[12.5px] text-ink-3">No content changes (a rename or mode change).</div>;
  }
  // Unified scrolls sideways at its longest line; split fits the pane and wraps.
  return (
    <div className={layout === "unified" ? "w-max min-w-full" : "w-full"}>
      {file.hunks.map((h, hi) => (
        <div key={hi}>
          <div className="bg-[var(--hunk-bg)] px-4 text-[var(--hunk-text)]">{h.header}</div>
          {layout === "unified"
            ? h.lines.map((l, li) => <UnifiedRow key={li} line={l} lang={lang} />)
            : splitRows(h.lines).map((r, ri) => <SplitRow key={ri} left={r.left} right={r.right} lang={lang} />)}
        </div>
      ))}
    </div>
  );
}

const ROW_BG: Record<string, string> = {
  add: "bg-[var(--add-bg)]",
  del: "bg-[var(--del-bg)]",
  ctx: "",
  note: "",
};

function UnifiedRow({ line, lang }: { line: DiffLine; lang: ReturnType<typeof langFor> }) {
  if (line.kind === "note") {
    return <div className="pl-[104px] text-ink-3 italic">{line.text}</div>;
  }
  const mark = line.kind === "add" ? "+" : line.kind === "del" ? "−" : " ";
  return (
    <div className={`flex ${ROW_BG[line.kind]}`}>
      <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{line.oldNo ?? ""}</span>
      <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{line.newNo ?? ""}</span>
      <span
        className={`w-4 shrink-0 select-none ${line.kind === "add" ? "text-[var(--add-text)]" : line.kind === "del" ? "text-[var(--del-text)]" : ""}`}
      >
        {mark}
      </span>
      <span className="pr-4 whitespace-pre">
        <Code line={line} lang={lang} />
      </span>
    </div>
  );
}

function SplitRow({ left, right, lang }: { left?: DiffLine; right?: DiffLine; lang: ReturnType<typeof langFor> }) {
  const side = (l: DiffLine | undefined, which: "old" | "new") => {
    if (!l) return <div className="flex min-w-0 bg-surface-2/40" />;
    if (l.kind === "note") return <div className="flex min-w-0 pl-12 text-ink-3 italic">{l.text}</div>;
    const kind = l.kind === "ctx" ? "ctx" : l.kind;
    return (
      <div className={`flex min-w-0 ${ROW_BG[kind]}`}>
        <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{which === "old" ? l.oldNo : l.newNo}</span>
        <span className="min-w-0 flex-1 pr-3 whitespace-pre-wrap [overflow-wrap:anywhere]">
          <Code line={l} lang={lang} />
        </span>
      </div>
    );
  };
  return (
    <div className="grid w-full grid-cols-2 divide-x divide-line">
      {side(left, "old")}
      {side(right, "new")}
    </div>
  );
}

/** A line's text with syntax colours and, inside changed lines, the changed words marked. */
function Code({ line, lang }: { line: DiffLine; lang: ReturnType<typeof langFor> }) {
  const text = line.text;
  const tokens = useMemo(() => highlight(text, lang), [text, lang]);
  if (!text) return <>{" "}</>;
  const changed = line.changed ?? [];
  const cuts = new Set<number>([0, text.length]);
  for (const t of tokens) {
    cuts.add(t.start);
    cuts.add(t.end);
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
    const [a, b] = [points[k], points[k + 1]];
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

function ImageCompare({ file, images }: { file: DiffFile; images: ImagePair }) {
  const before = file.status === "added" ? undefined : images.before;
  const after = file.status === "deleted" ? undefined : images.after;
  const pane = (label: string, src?: string) => (
    <figure className="min-w-0 flex-1">
      <figcaption className="mb-1.5 font-sans text-[11.5px] text-ink-3">{label}</figcaption>
      {src ? (
        <div className="flex min-h-[120px] items-center justify-center rounded-[2px] border border-line bg-[repeating-conic-gradient(var(--color-surface-2)_0%_25%,transparent_0%_50%)] bg-[length:16px_16px] p-2">
          <img src={src} alt={label} className="max-h-[360px] max-w-full object-contain" />
        </div>
      ) : (
        <div className="flex min-h-[120px] items-center justify-center rounded-[2px] border border-dashed border-line-2 font-sans text-[12px] text-ink-3">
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
