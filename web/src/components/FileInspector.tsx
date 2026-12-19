import { useEffect, useMemo, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import { PixelClose as X } from "./PixelIcons";
import { DiffViewer } from "./DiffViewer";
import { api, type GitBlame, type GitCommit, type GitRepo, errText } from "../lib/api";
import { highlightLines, langFor, TOKEN_CLASS, type Token } from "../lib/highlight";
import { SkeletonList, SkeletonText } from "./Loading";

export type InspectView = "blame" | "history";

const ZERO = /^0+$/;

function ago(unix: number): string {
  const s = Math.max(0, Date.now() / 1000 - unix);
  if (s < 3600) return `${Math.max(1, Math.floor(s / 60))}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  if (s < 86400 * 30) return `${Math.floor(s / 86400)}d ago`;
  return new Date(unix * 1000).toLocaleDateString(undefined, { month: "short", day: "numeric", year: "numeric" });
}


/** One file's blame (who last changed each line) and history (the commits that touched it). */
export function FileInspector({
  repo,
  path,
  view,
  onView,
  onClose,
  onOpenCommit,
}: {
  repo: GitRepo;
  path: string;
  view: InspectView;
  onView: (v: InspectView) => void;
  onClose: () => void;
  onOpenCommit: (sha: string) => void;
}) {
  return (
    <div className="flex max-h-[75vh] min-w-0 flex-col overflow-hidden rounded-[2px] border border-line bg-surface lg:max-h-none lg:min-h-0">
      <div className="flex shrink-0 items-center gap-3 border-b border-line px-3.5 py-2">
        <span className="min-w-0 flex-1 truncate font-mono text-ui-meta text-ink">{path}</span>
        <Tabs selectedKey={view} onSelectionChange={(k) => onView(k === "history" ? "history" : "blame")}>
          <TabList aria-label="File view" className="inline-flex shrink-0 overflow-hidden rounded-[2px] border border-line-2">
            {(["blame", "history"] as const).map((v) => (
              <Tab
                key={v}
                id={v}
                className="inline-flex h-7 cursor-pointer items-center px-2.5 text-ui-meta text-ink-2 outline-none data-focus-visible:bg-surface-2 data-hovered:text-ink data-selected:bg-accent-bg data-selected:text-ink"
              >
                {v === "blame" ? "Blame" : "History"}
              </Tab>
            ))}
          </TabList>
        </Tabs>
        <button
          type="button"
          aria-label="Close"
          onClick={onClose}
          className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
        >
          <X className="h-5 w-5" />
        </button>
      </div>
      {view === "blame" ? (
        <BlameView repo={repo} path={path} onOpenCommit={onOpenCommit} />
      ) : (
        <FileHistory repo={repo} path={path} onOpenCommit={onOpenCommit} />
      )}
    </div>
  );
}

function BlameView({ repo, path, onOpenCommit }: { repo: GitRepo; path: string; onOpenCommit: (sha: string) => void }) {
  const [blame, setBlame] = useState<GitBlame | null>(null);
  const [error, setError] = useState<string | null>(null);
  const lang = useMemo(() => langFor(path), [path]);
  // Blame has every line of the file, so it's coloured as one file.
  const tokens = useMemo(() => (blame ? highlightLines(blame.lines.map((l) => l.text), lang) : []), [blame, lang]);

  useEffect(() => {
    let cancelled = false;
    setBlame(null);
    setError(null);
    api
      .gitBlame(repo, path)
      .then((b) => !cancelled && setBlame(b))
      .catch((err: unknown) => !cancelled && setError(errText(err, "Failed to blame")));
    return () => {
      cancelled = true;
    };
  }, [repo, path]);

  if (error) return <div className="p-6 text-ui-body text-err">{error}</div>;
  if (!blame) return <div className="p-6 text-ui-body text-ink-3">Reading blame...</div>;
  if (blame.lines.length === 0) return <div className="p-6 text-ui-body text-ink-3">Empty file.</div>;

  // Runs of consecutive lines from the same commit share one label and a band.
  let band = 0;
  return (
    <div className="min-h-0 flex-1 overflow-auto font-mono text-ui-meta leading-5">
      <div className="w-max min-w-full">
        {blame.lines.map((l, i) => {
          const first = i === 0 || blame.lines[i - 1]?.sha !== l.sha;
          if (first && i > 0) band++;
          const uncommitted = ZERO.test(l.sha);
          const c = blame.commits[l.sha];
          return (
            <div key={i} className={`flex ${band % 2 ? "bg-surface-2/50" : ""} ${first && i > 0 ? "border-t border-line" : ""}`}>
              <button
                type="button"
                disabled={!first || uncommitted}
                onClick={() => onOpenCommit(l.sha)}
                title={first && !uncommitted && c ? `${c.summary}\n${c.author}, ${new Date(c.time * 1000).toLocaleString()}` : undefined}
                className="flex w-[300px] shrink-0 items-center gap-2 border-r border-line px-2.5 text-left font-sans text-ui-meta disabled:cursor-default"
              >
                {first &&
                  (uncommitted ? (
                    <span className="text-accent-ink">Not committed yet</span>
                  ) : (
                    <>
                      <span className="shrink-0 font-mono text-ink-2 hover:text-ink">{l.sha.slice(0, 7)}</span>
                      <span className="min-w-0 flex-1 truncate text-ink">{c?.summary}</span>
                      <span className="shrink-0 text-ink-3">{c && ago(c.time)}</span>
                    </>
                  ))}
              </button>
              <span className="w-12 shrink-0 pr-2 text-right text-ink-3 select-none">{l.line}</span>
              <span className="pr-4 whitespace-pre">
                <Highlighted text={l.text} tokens={tokens[i] ?? []} />
              </span>
            </div>
          );
        })}
      </div>
    </div>
  );
}

function Highlighted({ text, tokens }: { text: string; tokens: Token[] }) {
  if (!text) return <>{" "}</>;
  const parts = [];
  let at = 0;
  for (const t of tokens) {
    if (t.start > at) parts.push(text.slice(at, t.start));
    parts.push(
      <span key={t.start} className={TOKEN_CLASS[t.kind]}>
        {text.slice(t.start, t.end)}
      </span>,
    );
    at = t.end;
  }
  if (at < text.length) parts.push(text.slice(at));
  return <>{parts}</>;
}

function FileHistory({ repo, path, onOpenCommit }: { repo: GitRepo; path: string; onOpenCommit: (sha: string) => void }) {
  const [commits, setCommits] = useState<GitCommit[] | null>(null);
  const [more, setMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [open, setOpen] = useState<string | null>(null);
  const [diff, setDiff] = useState<{ sha: string; text: string } | null>(null);

  useEffect(() => {
    let cancelled = false;
    setCommits(null);
    setError(null);
    api
      .gitLog(repo, 0, 50, path)
      .then((r) => {
        if (cancelled) return;
        setCommits(r.commits);
        setMore(r.more);
        if (r.commits[0]) setOpen(r.commits[0].sha);
      })
      .catch((err: unknown) => !cancelled && setError(errText(err, "Failed to load history")));
    return () => {
      cancelled = true;
    };
  }, [repo, path]);

  // The change to this file in the open commit. History follows renames, so in
  // an older commit the file may have had another name and show nothing under
  // this one; then the whole commit is shown.
  useEffect(() => {
    if (!open) return;
    let cancelled = false;
    setDiff(null);
    api
      .gitCommit(repo, open, path)
      .then((d) => {
        if (cancelled) return;
        if (d.diff.trim()) {
          setDiff({ sha: open, text: d.diff });
          return;
        }
        // Empty under this name: the file had another name then.
        return api.gitCommit(repo, open).then((all) => !cancelled && setDiff({ sha: open, text: all.diff }));
      })
      .catch((err: unknown) => !cancelled && setDiff({ sha: open, text: `# ${errText(err, "Failed to load the change")}` }));
    return () => {
      cancelled = true;
    };
  }, [repo, open, path]);

  if (error) return <div className="p-6 text-ui-body text-err">{error}</div>;
  if (!commits) return <SkeletonList rows={5} />;
  if (commits.length === 0) return <div className="p-6 text-ui-body text-ink-3">No commits touch this file yet.</div>;

  return (
    <div className="min-h-0 flex-1 overflow-auto">
      {commits.map((c) => {
        const isOpen = open === c.sha;
        return (
          <div key={c.sha} className="border-b border-line last:border-b-0">
            <div className={`flex items-center gap-2 px-3.5 py-2 ${isOpen ? "bg-accent-bg" : "hover:bg-surface-2"}`}>
              <button type="button" onClick={() => setOpen(isOpen ? null : c.sha)} className="min-w-0 flex-1 text-left">
                <div className="truncate text-ui-body text-ink">{c.subject}</div>
                <div className="mt-0.5 flex gap-2 font-mono text-ui-caption text-ink-3">
                  <span className="text-ink-2">{c.short}</span>
                  <span className="truncate">{c.author}</span>
                  <span>{ago(c.time)}</span>
                  {c.unpushed && <span className="text-accent-ink">↑ local</span>}
                </div>
              </button>
              <button
                type="button"
                onClick={() => onOpenCommit(c.sha)}
                title="Open the whole commit"
                className="shrink-0 rounded-[2px] border border-line-2 px-1.5 text-ui-caption text-ink-2 hover:border-line-strong hover:text-ink"
              >
                Commit
              </button>
            </div>
            {isOpen && (
              <div className="flex max-h-[60vh] flex-col border-t border-line">
                {diff?.sha === c.sha ? (
                  <DiffViewer
                    text={diff.text}
                    repo={repo}
                    versions={(f) => ({
                      before: f.oldPath ? { rev: `${c.sha}^`, path: f.oldPath } : undefined,
                      after: f.newPath ? { rev: c.sha, path: f.newPath } : undefined,
                    })}
                  />
                ) : (
                  <SkeletonText lines={6} className="p-4 font-mono" />
                )}
              </div>
            )}
          </div>
        );
      })}
      {more && (
        <button
          type="button"
          onClick={() => void (async () => {
            const r = await api.gitLog(repo, commits.length, 50, path);
            setCommits([...commits, ...r.commits]);
            setMore(r.more);
          })()}
          className="block w-full px-3.5 py-2.5 text-center text-ui-meta text-ink-2 hover:bg-surface-2 hover:text-ink"
        >
          Load older commits
        </button>
      )}
    </div>
  );
}
