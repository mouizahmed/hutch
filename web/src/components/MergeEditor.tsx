import { useEffect, useMemo, useState } from "react";
import { api, APIError } from "../lib/api";
import { assemble, parseConflicts, resolved, type Choice, type ConflictBlock } from "../lib/conflicts";

const OPTIONS: Array<{ take: Exclude<Choice["take"], "edit">; label: (o: string, t: string) => string }> = [
  { take: "ours", label: (o) => o },
  { take: "theirs", label: (_, t) => t },
  { take: "ours-theirs", label: () => "Both, mine first" },
  { take: "theirs-ours", label: () => "Both, theirs first" },
];

function errText(err: unknown, fallback: string): string {
  return err instanceof Error ? err.message : fallback;
}

/**
 * A conflicted file, conflict by conflict: the two versions side by side and
 * a choice for each (one side, both, or an edit). Saving writes the file with
 * a revision check and marks it resolved.
 */
export function MergeEditor({
  boxId,
  root,
  path,
  oursName,
  theirsName,
  onResolved,
  onNotify,
}: {
  boxId: string;
  /** The worktree folder (relative to /workspace) the path is in, if not the main checkout. */
  root?: string;
  path: string;
  /** What the two sides are, in words: "Keep mine" / "Take main" and the like. */
  oursName: string;
  theirsName: string;
  onResolved: (path: string) => Promise<boolean>;
  onNotify: (msg: string) => void;
}) {
  const [file, setFile] = useState<{ content: string; revision?: string } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [choices, setChoices] = useState<Array<Choice | undefined>>([]);
  const [saving, setSaving] = useState(false);

  const filePath = root ? `${root}/${path}` : path;
  const load = () => {
    setFile(null);
    setError(null);
    setChoices([]);
    api
      .readWorkspaceFile(boxId, filePath)
      .then((f) => {
        if (f.binary || f.too_large) setError("This file can't be merged here; take a side instead.");
        else setFile({ content: f.content, revision: f.revision });
      })
      .catch((err: unknown) => setError(errText(err, "Failed to read the file")));
  };
  useEffect(load, [boxId, filePath]);

  const segments = useMemo(() => (file ? parseConflicts(file.content) : []), [file]);
  const blocks = segments.filter((s): s is ConflictBlock => s.kind === "conflict");
  const result = assemble(segments, choices);
  const decided = choices.filter(Boolean).length;

  const choose = (i: number, c: Choice | undefined) =>
    setChoices((prev) => {
      const next = [...prev];
      next[i] = c;
      return next;
    });

  const save = async () => {
    if (result === null || !file) return;
    setSaving(true);
    setError(null);
    try {
      await api.writeWorkspaceFile(boxId, { path: filePath, content: result, base_revision: file.revision });
      if (await onResolved(path)) onNotify(`Resolved ${path}`);
    } catch (err) {
      setError(
        err instanceof APIError && err.code === "conflict"
          ? "The file changed while you were merging (an agent or a terminal). Reload it and choose again."
          : errText(err, "Failed to save"),
      );
    } finally {
      setSaving(false);
    }
  };

  const frame = "flex max-h-[75vh] min-w-0 flex-col overflow-hidden rounded-[2px] border border-line bg-surface lg:max-h-none lg:min-h-0";
  if (error && !file) return <div className={`${frame} p-6 text-[13px] text-err`}>{error}</div>;
  if (!file) return <div className={`${frame} p-6 text-[13px] text-ink-3`}>Reading {path}...</div>;
  if (blocks.length === 0) {
    return (
      <div className={`${frame} p-6 text-[13px] text-ink-2`}>
        No conflict markers left in {path}. If it's ready, mark it resolved.
        <div className="mt-3">
          <button
            type="button"
            onClick={() => void onResolved(path)}
            className="h-11 rounded-[2px] bg-cta px-4 text-[14px] font-medium text-cta-ink hover:bg-cta-hover"
          >
            Mark resolved
          </button>
        </div>
      </div>
    );
  }

  let b = 0;
  return (
    <div className={frame}>
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-b border-line px-3.5 py-2">
        <span className="min-w-0 truncate font-mono text-[12.5px] text-ink">
          {path} · {decided}/{blocks.length} conflict{blocks.length === 1 ? "" : "s"} decided
        </span>
        <span className="flex gap-2">
          <button type="button" onClick={load} className="h-11 rounded-[2px] border border-line-2 px-4 text-[14px] text-ink-2 hover:text-ink">
            Reload
          </button>
          <button
            type="button"
            disabled={result === null || saving}
            onClick={() => void save()}
            className="h-11 rounded-[2px] bg-cta px-4 text-[14px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
          >
            {saving ? "Saving..." : "Save and mark resolved"}
          </button>
        </span>
      </div>
      {error && <div className="shrink-0 border-b border-err-line bg-err-bg px-3.5 py-2 text-[12.5px] text-err">{error}</div>}
      <div className="min-h-0 flex-1 overflow-auto font-mono text-[12px] leading-5">
        {segments.map((s, si) => {
          if (s.kind === "text") {
            // Unchanged text between conflicts, folded to its edges.
            const lines = s.lines;
            const shown = lines.length > 8 ? [...lines.slice(0, 3), null, ...lines.slice(-3)] : lines;
            return (
              <div key={si} className="px-4 py-1 text-ink-3">
                {shown.map((l, i) =>
                  l === null ? (
                    <div key={i} className="font-sans text-[11px]">
                      … {lines.length - 6} unchanged lines
                    </div>
                  ) : (
                    <div key={i} className="whitespace-pre">
                      {l || " "}
                    </div>
                  ),
                )}
              </div>
            );
          }
          const i = b++;
          return (
            <ConflictView
              key={si}
              index={i}
              block={s}
              choice={choices[i]}
              oursName={oursName}
              theirsName={theirsName}
              onChoose={(c) => choose(i, c)}
            />
          );
        })}
      </div>
    </div>
  );
}

function ConflictView({
  index,
  block,
  choice,
  oursName,
  theirsName,
  onChoose,
}: {
  index: number;
  block: ConflictBlock;
  choice?: Choice;
  oursName: string;
  theirsName: string;
  onChoose: (c: Choice | undefined) => void;
}) {
  const side = (title: string, label: string, lines: string[], tone: "del" | "add", active: boolean) => (
    <div className={`min-w-0 ${active ? "ring-2 ring-accent ring-inset" : ""}`}>
      <div className="flex items-center justify-between gap-2 border-b border-line bg-surface-2 px-3 py-1 font-sans text-[11.5px]">
        <span className="text-ink">{title}</span>
        <span className="truncate font-mono text-ink-3">{label}</span>
      </div>
      <div className={tone === "del" ? "bg-[var(--del-bg)]" : "bg-[var(--add-bg)]"}>
        {lines.length === 0 ? (
          <div className="px-3 py-1 font-sans text-[11.5px] text-ink-3 italic">(nothing)</div>
        ) : (
          lines.map((l, k) => (
            <div key={k} className="px-3 whitespace-pre-wrap [overflow-wrap:anywhere]">
              {l || " "}
            </div>
          ))
        )}
      </div>
    </div>
  );
  const take = choice?.take;
  return (
    <div className="border-y border-warn">
      <div className="flex flex-wrap items-center gap-1.5 bg-surface-2 px-3 py-1.5 font-sans">
        <span className="mr-1 text-[12px] text-ink">Conflict {index + 1}</span>
        {OPTIONS.map((o) => (
          <button
            key={o.take}
            type="button"
            aria-pressed={take === o.take}
            onClick={() => onChoose({ take: o.take })}
            className={`h-7 rounded-[2px] border px-2 text-[12px] ${
              take === o.take ? "border-accent-line bg-accent-bg text-ink" : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
            }`}
          >
            {o.label(oursName, theirsName)}
          </button>
        ))}
        <button
          type="button"
          aria-pressed={take === "edit"}
          onClick={() => onChoose({ take: "edit", text: resolved(block, choice && choice.take !== "edit" ? choice : { take: "ours-theirs" }).join("\n") })}
          className={`h-7 rounded-[2px] border px-2 text-[12px] ${
            take === "edit" ? "border-accent-line bg-accent-bg text-ink" : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
          }`}
        >
          Edit
        </button>
        {choice && (
          <button type="button" onClick={() => onChoose(undefined)} className="ml-auto text-[11.5px] text-ink-3 hover:text-ink">
            Undo choice
          </button>
        )}
      </div>
      <div className="grid grid-cols-1 divide-line border-t border-line sm:grid-cols-2 sm:divide-x">
        {side(oursName, block.oursLabel, block.ours, "del", take === "ours" || take === "ours-theirs" || take === "theirs-ours")}
        {side(theirsName, block.theirsLabel, block.theirs, "add", take === "theirs" || take === "ours-theirs" || take === "theirs-ours")}
      </div>
      {block.base && block.base.length > 0 && (
        <details className="border-t border-line px-3 py-1 font-sans text-[11.5px] text-ink-3">
          <summary className="cursor-pointer">Common ancestor ({block.base.length} lines)</summary>
          <pre className="mt-1 font-mono text-[12px] whitespace-pre-wrap text-ink-2">{block.base.join("\n")}</pre>
        </details>
      )}
      {choice?.take === "edit" ? (
        <textarea
          value={choice.text}
          onChange={(e) => onChoose({ take: "edit", text: e.target.value })}
          rows={Math.min(16, Math.max(3, choice.text.split("\n").length + 1))}
          spellCheck={false}
          aria-label={`Resolution for conflict ${index + 1}`}
          className="block w-full border-t border-line bg-bg p-3 font-mono text-[12px] leading-5 text-ink outline-none"
        />
      ) : (
        choice && (
          <div className="border-t border-line bg-bg px-3 py-1">
            <div className="font-sans text-[11px] text-ink-3">Result</div>
            {resolved(block, choice).map((l, k) => (
              <div key={k} className="whitespace-pre-wrap text-ink">
                {l || " "}
              </div>
            ))}
          </div>
        )
      )}
    </div>
  );
}
