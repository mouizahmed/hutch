import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { CheckboxButton, CheckboxField, Separator } from "react-aria-components";
import {
  PixelArchive as Archive,
  PixelArrowDown as ArrowDown,
  PixelArrowLeft as ArrowLeft,
  PixelArrowUp as ArrowUp,
  PixelCheck as Check,
  PixelChevronDown as ChevronDown,
  PixelCopy as Copy,
  PixelFolder as Folder,
  PixelGitFork as Branch,
  PixelGitHub as GitHub,
  PixelMinus as Minus,
  PixelMore as More,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelSearch as Search,
  PixelTerminal as Terminal,
  PixelTrash as Trash,
  PixelUndo as Undo,
  AgentIcon,
} from "./PixelIcons";
import { agentLabel } from "./ConsoleDrawer";
import { useDialog } from "../lib/dialogs";
import { OpenPRModal } from "./BoxOps";
import { useEnvironments } from "../lib/environmentNames";
import { gitRepoPaths, workspacePath } from "../lib/environments";
import { ActionButton } from "./Buttons";
import { AddRepoModal } from "./EnvironmentRepos";
import { DiffViewer, type FileVersions } from "./DiffViewer";
import { PageTabs } from "./PageTabs";
import { PixelSelect } from "./PixelSelect";
import { FileInspector, type InspectView } from "./FileInspector";
import { ActionItem, ActionMenu } from "./Menus";
import { MergeEditor } from "./MergeEditor";
import type { DiffFile } from "../lib/diff";
import { ago } from "../lib/ago";
import { copyText } from "../lib/clipboard";
import { joinMessage, splitMessage } from "../lib/commit";
import {
  api,
  APIError,
  type Box,
  type GitAction,
  type GitBranch,
  type GitCommit,
  type GitCommitDetail,
  type GitFile,
  type GitRepo,
  type GitStash,
  type GitWorktree,
  type GitStatus,
  type PullRequestStatus,
  errText,
} from "../lib/api";
import { WakeGate } from "./WakeGate";
import { useProfileAgents } from "../lib/hooks";
import { Loading, SkeletonField, SkeletonLine, SkeletonList, SkeletonText } from "./Loading";

/** What the page says while it runs one of these. */
const WORKING: Partial<Record<string, string>> = { fetch: "fetching...", pull: "pulling...", push: "pushing...", update: "updating...", stash: "stashing..." };

/** More new files than this aren't in the combined diff: each is a read of the box. */
const MAX_NEW_FILES = 20;

interface GitViewProps {
  box: Box;
  /** The worktree folder (relative to /workspace) shown; the main checkout when unset. */
  wt?: string | undefined;
  onWorktree: (wt: string | undefined) => void;
  /** Start a thread (an agent, or a shell when unset) in a folder and show it. */
  onStartThread: (agent: string | undefined, dir: string) => Promise<void>;
  onBack: () => void;
  onWake: () => Promise<void>;
  onNotify: (msg: string) => void;
}

type DiffMode = "staged" | "unstaged" | "untracked" | "all" | "stash" | "merge";

interface Selection {
  mode: DiffMode;
  path?: string | undefined;
  /** The stash entry, for mode "stash". */
  index?: number | undefined;
}

const isStaged = (f: GitFile) => f.kind !== "untracked" && f.kind !== "conflict" && f.index !== ".";
const isUnstaged = (f: GitFile) => f.kind !== "untracked" && f.kind !== "conflict" && f.worktree !== ".";

function letterColor(c: string): string {
  switch (c) {
    case "A":
    case "?":
      return "text-ok";
    case "D":
      return "text-err";
    case "U":
      return "text-err";
    default:
      return "text-warn";
  }
}


function BranchSkeleton() {
  return (
    <div role="status" aria-label="Loading the branch" className="mb-6 flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-[2px] bg-surface min-h-[70px] px-5 py-3">
      <div className="space-y-2.5">
        <SkeletonLine width="200px" className="h-[14px]" />
        <SkeletonLine width="260px" className="opacity-60" />
      </div>
      <SkeletonLine width="180px" className="opacity-60" />
    </div>
  );
}

/** The page until its box is here. */
export function GitSkeleton({ id, onBack }: { id: string; onBack: () => void }) {
  return (
    <div className="flex w-full flex-col lg:h-[calc(100dvh-4rem)]">
      <button type="button" onClick={onBack} className="mb-3 inline-flex shrink-0 items-center gap-1.5 self-start text-ui-body text-ink-2 hover:text-ink">
        <ArrowLeft className="h-4 w-4" />
        {id}
      </button>
      <div className="mb-6 flex shrink-0 items-center justify-between gap-4">
        <h1 className="font-mono text-ui-title leading-none font-medium tracking-[-0.01em] text-ink">Git</h1>
        <SkeletonField width="110px" />
      </div>
      <BranchSkeleton />
      <div className="mb-6 shrink-0">
        <PageTabs
          label="Git view"
          tabs={[
            ["changes", "Changes"],
            ["history", "History"],
          ]}
          active="changes"
          onChange={() => undefined}
        />
      </div>
      <div className="grid grid-cols-1 gap-[2px] lg:min-h-0 lg:flex-1 lg:grid-cols-[360px_minmax(0,1fr)]">
        <SkeletonList rows={6} rowClassName="px-3 py-3" className="rounded-[2px] bg-surface" />
        <SkeletonText lines={8} className="rounded-[2px] bg-surface p-3" />
      </div>
    </div>
  );
}

/** The Git page of a box: with several repositories, one at a time. */
export function GitView(props: GitViewProps) {
  const environment = useEnvironments().get(props.box.environment ?? "");
  const [picked, setPicked] = useState<string>();
  const [reported, setReported] = useState<string[]>();
  const paths = gitRepoPaths(reported, environment);
  const [adding, setAdding] = useState(false);
  // Unpicked is hutchd's default, /workspace; side-by-side layouts have none there.
  const repoPath = picked ?? (paths.length > 0 && !paths.includes(".") ? paths[0] : undefined);
  const selector =
    paths.length > 1 ? (
      <PixelSelect
        ariaLabel="Repository"
        value={repoPath ?? "."}
        onChange={(path) => {
          setPicked(path);
          // A worktree belongs to the repository it was opened from.
          if (props.wt) props.onWorktree(undefined);
        }}
        options={paths.map((p) => ({ value: p, label: workspacePath(p) }))}
        className="w-[200px]! max-sm:ml-3"
      />
    ) : null;
  return (
    <>
      <GitCheckout
        key={`${picked ?? ""}:${repoPath ?? ""}:${props.wt ?? ""}`}
        {...props}
        repoPath={repoPath === "." ? undefined : repoPath}
        selector={selector}
        onRepos={setReported}
        onAddRepo={() => setAdding(true)}
      />
      {adding && (
        <AddBoxRepo
          box={props.box}
          paths={reported ?? []}
          onClose={() => setAdding(false)}
          onAdded={(path, account) => {
            setAdding(false);
            const now = account === undefined ? "" : account ? `, and ${props.box.id} uses the GitHub account ${account}` : `, and ${props.box.id} has no GitHub account now`;
            props.onNotify(`Added ${workspacePath(path)}${now}`);
            setReported([...(reported ?? []), path]);
            setPicked(path);
            if (props.wt) props.onWorktree(undefined);
          }}
        />
      )}
    </>
  );
}

function AddBoxRepo({ box, paths, onClose, onAdded }: { box: Box; paths: string[]; onClose: () => void; onAdded: (path: string, account?: string) => void }) {
  const [toEnvironment, setToEnvironment] = useState(false);
  return (
    <AddRepoModal
      // Only their folders are known here, so each stands for its repository.
      repos={paths.map((path) => ({ repo: path, path }))}
      account={box.github}
      // A box made without logins can't have an account.
      from={box.environment || !box.profile ? "box" : undefined}
      onClose={onClose}
      onAdd={async ({ repo, path, ref }, chosen, account) => {
        const changed = !box.environment && account !== (box.github ?? "");
        const added = await api.addBoxRepo(box.id, {
          repo,
          ...(chosen ? { path } : {}),
          ...(ref ? { ref } : {}),
          ...(changed ? { github: account || "none" } : {}),
          ...(toEnvironment ? { add_to_environment: true } : {}),
        });
        onAdded(added.path, changed ? account : undefined);
      }}
    >
      {box.environment && (
        <CheckboxField isSelected={toEnvironment} onChange={setToEnvironment}>
          <CheckboxButton className="group flex cursor-pointer items-center gap-2.5 text-ui-body text-ink">
            <span className="flex h-5 w-5 shrink-0 items-center justify-center rounded-[2px] border border-line-strong bg-bg text-transparent group-data-focus-visible:border-accent group-data-selected:text-accent">
              <Check className="h-4 w-4" />
            </span>
            Also add it to the environment
          </CheckboxButton>
        </CheckboxField>
      )}
    </AddRepoModal>
  );
}

function GitCheckout({
  box,
  wt,
  onWorktree,
  onStartThread,
  onBack,
  onWake,
  onNotify,
  repoPath,
  selector,
  onRepos,
  onAddRepo,
}: GitViewProps & {
  repoPath: string | undefined;
  selector: React.ReactNode;
  onRepos: (repos: string[]) => void;
  onAddRepo: () => void;
}) {
  // What its credential profile is signed in to.
  const agents = useProfileAgents(box.profile) ?? [];
  // Every git call goes to this checkout: a repository's main one, or a worktree.
  const main = useMemo<GitRepo>(() => (repoPath ? { box: box.id, repo: repoPath } : box.id), [box.id, repoPath]);
  const repo = useMemo<GitRepo>(
    () => (wt || repoPath ? { box: box.id, wt, repo: repoPath } : box.id),
    [box.id, wt, repoPath],
  );
  const [worktrees, setWorktrees] = useState<GitWorktree[] | null>(null);
  const loadWorktrees = useCallback(
    () =>
      api
        .gitWorktrees(main)
        .then((l) => {
          setWorktrees(l);
          return l;
        })
        .catch(() => null),
    [main],
  );
  useEffect(() => {
    if (box.state === "running") void loadWorktrees();
  }, [box.state, loadWorktrees]);
  const [busy, setBusy] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [selection, setSelection] = useState<Selection>({ mode: "all" });
  const { status, setStatus, loading, error, noRepo, asleepGate, live, load } = useGitStatus(repo, box.state, busy, wt, onWorktree, onNotify);
  const { value: prOpen, key: prKey, show: setPrOpen, close: closePR } = useDialog<true>();
  const repos = status?.repos;
  useEffect(() => {
    if (repos) onRepos(repos);
  }, [repos, onRepos]);
  const [tab, setTab] = useState<"changes" | "history">("changes");
  const [commitSha, setCommitSha] = useState<string | null>(null);
  // Comparing two commits: picking the second, then the pair (older, newer).
  const [compareBase, setCompareBase] = useState<string | null>(null);
  const [compare, setCompare] = useState<{ from: string; to: string } | null>(null);
  // A file's blame or history, opened from a diff or from Files (/…/git?file=path).
  const [inspect, setInspect] = useState<{ path: string; view: InspectView } | null>(() => {
    const file =
      new URLSearchParams(window.location.search).get("file") ??
      new URLSearchParams(window.location.hash.split("?")[1] ?? "").get("file");
    return file ? { path: file, view: "history" } : null;
  });
  const openCommit = (sha: string) => {
    setInspect(null);
    setTab("history");
    setCommitSha(sha);
  };
  const inspectFile = (path: string, view: InspectView) => {
    setInspect({ path, view });
    showPane();
  };



  const files = useMemo(() => status?.files ?? [], [status]);
  const stashes = useStashes(repo, status);
  // Nothing to list, commit, amend or bring back.
  const clean = !!status && files.length === 0 && stashes.length === 0 && !status.head_unpushed && !status.operation;
  const groups = useMemo(
    () => ({
      conflicts: files.filter((f) => f.kind === "conflict"),
      staged: files.filter(isStaged),
      unstaged: files.filter(isUnstaged),
      untracked: files.filter((f) => f.kind === "untracked"),
    }),
    [files],
  );

  // Asked as the page opens, with the branch the box last reported, so it runs
  // alongside the status; again whenever the live branch differs.
  const prBranch = status ? status.branch : wt ? worktrees?.find((w) => w.path === wt)?.branch : repoPath ? undefined : box.branch;
  const { pr, prError, prLoading, loadPR } = usePullRequest(repo, prBranch);

  const run = async (op: GitAction, body: Parameters<typeof api.gitAction>[2] = {}, done?: string) => {
    setBusy(op);
    setActionError(null);
    try {
      const res = await api.gitAction(repo, op, body);
      setStatus(res.status);
      if (res.conflicts) {
        onNotify("Stopped on conflicts: resolve them, then Continue");
      } else if (done) {
        onNotify(done);
      }
      if (op === "push") loadPR(res.status.branch, true);
      return true;
    } catch (err) {
      setActionError(errText(err, `git ${op} failed`));
      return false;
    } finally {
      setBusy(null);
    }
  };

  // The right-hand pane; on narrow screens it's below the lists, so choosing
  // something brings it into view.
  const paneRef = useRef<HTMLDivElement>(null);
  const showPane = () => {
    if (!window.matchMedia("(max-width: 1023px)").matches) return;
    requestAnimationFrame(() => paneRef.current?.scrollIntoView({ behavior: "smooth", block: "start" }));
  };
  const select = (mode: DiffMode, path?: string) => {
    setSelection({ mode, path });
    showPane();
  };
  // When a selected file moves between groups (staged it, say), follow it or fall back to all.
  useEffect(() => {
    if (!status || selection.mode === "all" || !selection.path) return;
    const f = files.find((x) => x.path === selection.path);
    const still =
      f &&
      ((selection.mode === "staged" && isStaged(f)) ||
        (selection.mode === "unstaged" && (isUnstaged(f) || f.kind === "conflict")) ||
        (selection.mode === "merge" && f.kind === "conflict") ||
        (selection.mode === "untracked" && f.kind === "untracked"));
    if (!still) {
      if (f && isStaged(f)) setSelection({ mode: "staged", path: f.path });
      else if (f && isUnstaged(f)) setSelection({ mode: "unstaged", path: f.path });
      else setSelection({ mode: "all" });
    }
  }, [status, files, selection]);

  // Delete a local branch: git refuses one that isn't merged, and that gets a
  // second, explicit question before forcing it.
  const deleteBranch = async (name: string) => {
    if (!window.confirm(`Delete the local branch ${name}? Its copy on origin, if any, stays.`)) return false;
    setActionError(null);
    try {
      setStatus((await api.gitAction(repo, "delete-branch", { branch: name })).status);
      onNotify(`Deleted ${name}`);
      return true;
    } catch (err) {
      const msg = errText(err, "Delete failed");
      if (!/not fully merged/i.test(msg)) {
        setActionError(msg);
        return false;
      }
      if (!window.confirm(`${name} has commits that aren't merged anywhere else. Delete it anyway? Those commits would be lost.`)) return false;
      return run("delete-branch", { branch: name, force: true }, `Deleted ${name}`);
    }
  };

  // Stage, unstage or discard part of a file: a patch built from the diff on screen.
  const applyPatch = async (patch: string, target: "index" | "worktree", reverse: boolean, done: string) => {
    setActionError(null);
    try {
      const res = await api.gitApply(repo, { patch, target, reverse });
      setStatus(res.status);
      onNotify(done);
      return true;
    } catch (err) {
      setActionError(errText(err, "Couldn't apply the change"));
      return false;
    }
  };

  // In a merge "ours" is this branch; in a rebase it's the base being rebased onto.
  const sides =
    status?.operation === "rebase"
      ? { ours: `Take ${status.base ?? "base"}`, theirs: "Keep mine" }
      : { ours: "Keep mine", theirs: `Take ${status?.operation === "merge" ? (status.base ?? "theirs") : "theirs"}` };

  const discard = (paths: string[], untracked: boolean) => {
    const what = paths.length === 1 ? paths[0] : `${paths.length} files`;
    const msg = untracked
      ? `Delete ${what} from ${box.id}? Untracked files can't be recovered.`
      : `Discard your unstaged changes to ${what}? This can't be undone.`;
    if (window.confirm(msg)) void run("discard", { paths }, untracked ? "Deleted" : "Discarded");
  };

  const onBase = !!status?.branch && !!status.base && status.branch === status.base;

  const push = () => {
    if (onBase && !window.confirm(`Push straight to ${status.branch}, the default branch, on origin? (Never forced.)`)) return;
    void run("push", {}, `Pushed ${status?.branch}`);
  };

  // Without an upstream there's no ahead count, only how far it is from the base.
  const unpushed = !status || status.detached ? 0 : status.upstream ? status.ahead : status.base_ahead;
  const sync = !status
    ? ""
    : busy && WORKING[busy]
      ? WORKING[busy]
      : [
          status.detached ? "not on a branch" : !status.upstream && !unpushed && "not on GitHub yet",
          unpushed > 0 && `${unpushed} commit${unpushed === 1 ? "" : "s"} not pushed`,
          status.behind > 0 && `${status.behind} to pull`,
          !!status.base_behind && !onBase && `${status.base_behind} behind ${status.base}`,
        ]
          .filter(Boolean)
          .join(", ") || "up to date with GitHub";
  const canUpdate = !!status?.base && !!status.branch && !onBase && !status.operation;
  const stashAll = () => {
    const msg = window.prompt("Stash every change, untracked files included. Name (optional):", "");
    if (msg !== null) void run("stash", { message: msg }, "Stashed");
  };

  return (
    <div className="flex w-full flex-col lg:h-[calc(100dvh-4rem)]">
      <button type="button" onClick={onBack} className="mb-3 inline-flex shrink-0 items-center gap-1.5 self-start text-ui-body text-ink-2 hover:text-ink">
        <ArrowLeft className="h-4 w-4" />
        {box.id}
      </button>

      <div className="mb-6 flex shrink-0 flex-wrap items-center justify-between gap-4">
        <h1 className="font-mono text-ui-title leading-none font-medium tracking-[-0.01em] text-ink">Git</h1>
        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            disabled={asleepGate || busy !== null}
            onClick={onAddRepo}
            className="inline-flex ui-button-secondary items-center gap-1.5 px-3.5 disabled:opacity-40"
          >
            <Plus className="h-4 w-4" />
            Add repository
          </button>
          <ActionMenu label="More Git actions" disabled={!status || busy !== null} trigger={<More className="h-5 w-5 text-ink-2" />}>
            <ActionItem icon={<ArrowDown />} label="Fetch" hint="Read what's new on GitHub" onAction={() => void run("fetch", {}, "Fetched")} />
            {canUpdate &&
              (
                [
                  ["merge", "Adds a merge commit. Safe on a pushed branch."],
                  ["rebase", "Replays your commits on top. Only while none is pushed."],
                ] as const
              ).map(([strategy, hint]) => (
                <ActionItem
                  key={strategy}
                  icon={<Branch />}
                  label={strategy === "merge" ? `Merge ${status.base} into this branch` : `Rebase onto ${status.base}`}
                  hint={hint}
                  onAction={() => void run("update", { strategy }, `Updated from ${status.base}`)}
                />
              ))}
            <Separator className="my-1.5 h-px bg-line-2" />
            <ActionItem icon={<Archive />} label="Stash all changes" disabled={files.length === 0 || !!status?.operation} onAction={stashAll} />
            <ActionItem
              icon={<RefreshCw />}
              label="Refresh"
              disabled={loading}
              onAction={() => {
                void load(false);
                loadPR(prBranch, true);
              }}
            />
          </ActionMenu>
          {(status?.base || box.base) &&
            (pr?.state === "OPEN" ? (
              <a
                href={pr.url}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4 leading-none"
              >
                <GitHub className="h-5 w-5" />
                View PR
              </a>
            ) : (
              <button
                type="button"
                disabled={!status || busy !== null || (prLoading && !pr)}
                title="Push this branch and open a pull request"
                onClick={() => setPrOpen(true)}
                className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4 leading-none disabled:opacity-40"
              >
                <GitHub className="h-5 w-5" />
                Open PR
              </button>
            ))}
        </div>
      </div>

      {!status && !asleepGate && !error && !noRepo && <BranchSkeleton />}
      {status && (
        <div className="mb-6 flex shrink-0 flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-[2px] bg-surface py-3 pr-2.5 pl-5">
          <div className="min-w-0">
            <BranchPicker
              repo={repo}
              worktrees={worktrees}
              here={worktrees?.find((w) => (wt ? w.path === wt : w.main))?.abs}
              onOpenWorktree={onWorktree}
              current={status.branch}
              label={status.detached ? `detached at ${status.commit?.slice(0, 7)}` : (status.branch ?? "HEAD")}
              disabled={busy !== null}
              onSwitch={(name) => run("switch", { branch: name }, `Switched to ${name}`)}
              onCreate={(name) => run("branch", { branch: name }, `On new branch ${name}`)}
              onCheckoutRemote={(name) => run("checkout-remote", { branch: name }, `Checked out ${name}`)}
              onRename={(name, to) => run("rename-branch", { branch: name, to }, `Renamed ${name} to ${to}`)}
              onDelete={deleteBranch}
            />
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 font-mono text-ui-meta text-ink-3">
              <span
                title={box.github ? "The GitHub account this box commits and pushes as" : "Without one, this box can't push to GitHub"}
                className={`inline-flex items-center gap-1.5 ${box.github ? "text-ink-2" : "text-warn"}`}
              >
                <GitHub className="h-4 w-4" />
                {box.github ?? "no GitHub account"}
              </span>
              <span title={status.upstream ? `Pushes to ${status.upstream}` : undefined}>· {sync}</span>
              {!live && <span title="Click anywhere to resume">· paused after ten idle minutes</span>}
              {pr ? (
                <PRChip pr={pr} />
              ) : (
                prError && <span title={prError}>· pull request status unavailable</span>
              )}
            </div>
          </div>
          <div className="flex flex-wrap items-center gap-x-1 gap-y-2 max-sm:-ml-3">
            {selector}
            <WorktreePicker
              box={box}
              repo={main}
              wt={wt}
              worktrees={worktrees}
              currentBranch={status.branch}
              disabled={busy !== null}
              onReload={loadWorktrees}
              onOpen={onWorktree}
              onNotify={onNotify}
              onError={setActionError}
            />
            {wt && <AgentHere agents={agents} onStart={(agent) => onStartThread(agent, `/workspace/${wt}`)} />}
            <ActionButton icon={<ArrowDown />} disabled={!status.upstream || busy !== null} onClick={() => void run("pull", {}, "Pulled")}>
              Pull
            </ActionButton>
            <ActionButton icon={<ArrowUp />} disabled={status.detached || busy !== null} onClick={push}>
              Push
            </ActionButton>
          </div>
        </div>
      )}

      {status?.operation && (
        <div className="mb-6 flex shrink-0 flex-wrap items-center justify-between gap-3 rounded-[2px] border border-warn bg-surface-2 px-5 py-2.5">
          <span className="text-ui-body text-ink">
            {status.operation === "rebase" ? `Rebasing onto ${status.base ?? "the base"}` : `${status.operation.charAt(0).toUpperCase()}${status.operation.slice(1)} in progress`}
            {groups.conflicts.length > 0
              ? `: ${groups.conflicts.length} conflicted file${groups.conflicts.length === 1 ? "" : "s"}. Open Merge… to choose conflict by conflict, take a whole side, or edit it in Files and mark it resolved; then Continue.`
              : ". No conflicts left: Continue to finish."}
          </span>
          <span className="flex gap-2">
            <button
              type="button"
              disabled={busy !== null}
              onClick={() => {
                if (window.confirm(`Abort the ${status.operation}? The branch goes back to where it was before it started.`)) {
                  void run("abort", {}, "Aborted");
                }
              }}
              className="ui-button border border-err-line bg-err-bg px-4 text-err disabled:opacity-45"
            >
              Abort
            </button>
            <button
              type="button"
              disabled={busy !== null || groups.conflicts.length > 0}
              onClick={() => void run("continue", {}, `Finished the ${status.operation}`)}
              className="ui-button-primary px-4 disabled:opacity-45"
            >
              Continue
            </button>
          </span>
        </div>
      )}
      {status && (onBase || status.detached) && !status.operation && (
        <div className="mb-6 shrink-0 rounded-[2px] border border-line-2 bg-surface-2 px-5 py-2.5 text-ui-meta text-ink-2">
          {status.detached
            ? "HEAD is detached. Create a branch before committing so the work has a name."
            : `You're on ${status.branch}, the default branch. A pull request needs its own branch: create one from the branch menu; uncommitted changes come along.`}
        </div>
      )}
      {actionError && (
        <div className="mb-6 flex shrink-0 items-start justify-between gap-3 rounded-[2px] border border-err-line bg-err-bg px-5 py-2.5 font-mono text-ui-meta whitespace-pre-wrap text-err">
          <span>{actionError}</span>
          <button type="button" onClick={() => setActionError(null)} className="shrink-0 font-sans text-ui-meta underline">
            Dismiss
          </button>
        </div>
      )}

      {asleepGate ? (
        <WakeGate
          box={box}
          action="Wake and load changes"
          onWake={async () => {
            await onWake();
            await load(true);
          }}
        >
          Last reported: {box.changes ?? 0} changed files, {box.unpushed ?? 0} unpushed commits. Git is read from the running box.
        </WakeGate>
      ) : error ? (
        <div className="rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-ui-body text-err">{error}</div>
      ) : noRepo ? (
        <div className="rounded-[2px] bg-surface px-5 py-4 text-ui-body text-ink-2">
          No Git repository in {workspacePath(repoPath ?? ".")}. Run <span className="font-mono text-ink">git init</span> there, or add a repository.
        </div>
      ) : (
        <>
        <div className="mb-6 shrink-0">
          <PageTabs
            label="Git view"
            tabs={[
              ["changes", files.length ? `Changes ${files.length}${status?.truncated ? "+" : ""}` : "Changes"],
              ["history", "History"],
            ]}
            active={tab}
            onChange={setTab}
          />
        </div>
        {tab === "changes" && clean && !inspect ? (
          <div className="rounded-[2px] bg-surface px-5 py-4 text-ui-body text-ink-3">No changes since the last commit.</div>
        ) : (
        <div className="grid grid-cols-1 gap-[2px] lg:min-h-0 lg:flex-1 lg:grid-cols-[360px_minmax(0,1fr)] lg:grid-rows-[minmax(0,1fr)]">
          <div className="flex min-w-0 flex-col gap-[2px] lg:min-h-0">
            {tab === "history" ? (
              <HistoryList
                repo={repo}
                refreshKey={
                  status
                    ? `${status.branch ?? ""}:${status.commit ?? ""}:${status.ahead}:${status.behind}:${status.base_ahead}:${status.base_behind}:${status.operation ?? ""}`
                    : null
                }
                selected={compare ? null : commitSha}
                onSelect={(sha, auto) => {
                  setCompare(null);
                  setCommitSha(sha);
                  if (!auto) showPane();
                }}
                compareBase={compareBase}
                onCompare={(from, to) => {
                  setCompareBase(null);
                  setCompare({ from, to });
                  showPane();
                }}
                onCancelCompare={() => setCompareBase(null)}
              />
            ) : (
            <>
            <div className="max-h-[50vh] overflow-auto rounded-[2px] bg-surface lg:max-h-none lg:min-h-0 lg:flex-1">
              {files.length > 0 && <button
                type="button"
                onClick={() => select("all")}
                className={`flex min-h-10 w-full items-center justify-between border-b-2 border-bg px-3 text-left text-ui-body ${
                  selection.mode === "all" ? "bg-surface-3 text-ink" : "text-ink-2 hover:bg-surface-2"
                }`}
              >
                <span className="font-medium">All changes</span>
                <span className="font-mono text-ui-meta text-ink-3">{files.length} file{files.length === 1 ? "" : "s"}</span>
              </button>}
              {!status ? <SkeletonList rows={6} rowClassName="px-3 py-3" /> : files.length === 0 && <div className="p-3 text-ui-body text-ink-3">No changes.</div>}
              <Group
                title="Conflicts"
                pinned
                files={groups.conflicts}
                mode="merge"
                selection={selection}
                onSelect={select}
                actions={(f) => [
                  { label: "Merge…", title: "Resolve conflict by conflict, side by side", run: () => select("merge", f.path) },
                  { label: sides.ours, run: () => void run("resolve", { paths: [f.path], side: "ours" }, `${sides.ours}: ${f.path}`) },
                  { label: sides.theirs, run: () => void run("resolve", { paths: [f.path], side: "theirs" }, `${sides.theirs}: ${f.path}`) },
                  { label: "Resolved", title: "Mark resolved after editing it", run: () => void run("stage", { paths: [f.path] }, "Marked resolved") },
                ]}
              />
              <Group
                title="Staged"
                files={groups.staged}
                mode="staged"
                code={(f) => f.index}
                selection={selection}
                onSelect={select}
                header={{ label: "Unstage all", run: () => void run("unstage", { all: true }) }}
                actions={(f) => [{ label: "Unstage", icon: <Minus />, run: () => void run("unstage", { paths: [f.path] }) }]}
              />
              <Group
                title="Changes"
                files={groups.unstaged}
                mode="unstaged"
                code={(f) => f.worktree}
                selection={selection}
                onSelect={select}
                header={{ label: "Stage all", run: () => void run("stage", { paths: groups.unstaged.map((f) => f.path) }) }}
                actions={(f) => [
                  { label: "Discard changes", icon: <Undo />, danger: true, run: () => discard([f.path], false) },
                  { label: "Stage", icon: <Plus />, run: () => void run("stage", { paths: [f.path] }) },
                ]}
              />
              <Group
                title="New files"
                files={groups.untracked}
                mode="untracked"
                code={() => "?"}
                selection={selection}
                onSelect={select}
                header={{ label: "Stage all", run: () => void run("stage", { paths: groups.untracked.map((f) => f.path) }) }}
                actions={(f) => [
                  { label: "Delete file", icon: <Trash />, danger: true, run: () => discard([f.path], true) },
                  { label: "Stage", icon: <Plus />, run: () => void run("stage", { paths: [f.path] }) },
                ]}
              />
              {status?.truncated && <div className="px-3 py-2 text-ui-meta text-warn">Only the first 2000 files are listed.</div>}
              <StashList
                stashes={stashes}
                status={status}
                busy={busy !== null}
                selected={selection.mode === "stash" ? selection.index : undefined}
                onSelect={(index) => {
                  setSelection({ mode: "stash", index });
                  showPane();
                }}
                onRun={(op, index, done) => {
                  // A pop or a drop renumbers the stashes after it.
                  if (op !== "stash-apply" && selection.mode === "stash") setSelection({ mode: "all" });
                  void run(op, { index }, done);
                }}
              />
            </div>

            <CommitBox repo={repo} status={status} staged={groups.staged.length} busy={busy} run={run} />
            </>
            )}
          </div>

          {/* On a phone the panes stack: choosing something scrolls here. */}
          <div ref={paneRef} className="flex min-h-[70vh] min-w-0 scroll-mt-4 flex-col lg:min-h-0 lg:[&>*]:flex-1">
          {inspect ? (
            <FileInspector
              repo={repo}
              path={inspect.path}
              view={inspect.view}
              onView={(v) => setInspect({ ...inspect, view: v })}
              onClose={() => setInspect(null)}
              onOpenCommit={openCommit}
            />
          ) : tab === "history" && compare ? (
            <ComparePane repo={repo} from={compare.from} to={compare.to} onClose={() => setCompare(null)} onFileAction={inspectFile} />
          ) : tab === "history" ? (
            <CommitPane
              repo={repo}
              sha={commitSha}
              onNotify={onNotify}
              onFileAction={inspectFile}
              busy={busy !== null || !!status?.operation}
              onRevert={(sha, subject) => {
                if (window.confirm(`Revert "${subject}"? A new commit undoes its changes; history isn't rewritten.`)) {
                  void run("revert", { commit: sha }, `Reverted ${sha.slice(0, 7)}`);
                }
              }}
              branch={status?.branch}
              onCherryPick={(sha, subject) => {
                if (window.confirm(`Cherry-pick "${subject}" onto ${status?.branch ?? "the current branch"}? Its change is applied as a new commit here.`)) {
                  void run("cherry-pick", { commit: sha }, `Cherry-picked ${sha.slice(0, 7)}`);
                }
              }}
              onBranchFrom={(sha) => {
                const name = window.prompt(`New branch at ${sha.slice(0, 7)}:`)?.trim();
                if (name) void run("branch", { branch: name, commit: sha }, `On new branch ${name}`);
              }}
              onCompareFrom={(sha) => {
                setCompare(null);
                setCompareBase(sha);
              }}
            />
          ) : selection.mode === "merge" && selection.path ? (
            <MergeEditor
              key={selection.path}
              boxId={box.id}
              root={wt ?? repoPath}
              path={selection.path}
              oursName={sides.ours}
              theirsName={sides.theirs}
              onNotify={onNotify}
              onResolved={(p) => run("stage", { paths: [p] })}
            />
          ) : (
            <DiffPane repo={repo} selection={selection} status={status} applyPatch={applyPatch} onFileAction={inspectFile} />
          )}
          </div>
        </div>
        )}
        </>
      )}
      {prOpen && (
        <OpenPRModal
          key={prKey}
          box={box}
          wt={wt}
          repo={repoPath}
          onClose={() => {
            closePR();
            void load(false);
            loadPR(prBranch, true);
          }}
        />
      )}
    </div>
  );
}

/** useGitStatus reads a checkout's git status. While the page is visible, the
 * box awake and the page used in the last ten minutes, it re-reads it every few
 * seconds so an agent's edits show up (live); a forgotten tab stops asking, so it
 * doesn't keep the box busy. A missing worktree goes back to the main checkout. */
function useGitStatus(
  repo: GitRepo,
  boxState: Box["state"],
  busy: string | null,
  wt: string | undefined,
  onWorktree: (wt: string | undefined) => void,
  onNotify: (msg: string) => void,
) {
  const [status, setStatus] = useState<GitStatus | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // The box has no repository here, which is no error for an environment without one.
  const [noRepo, setNoRepo] = useState(false);
  const [asleepGate, setAsleepGate] = useState(boxState !== "running");
  const [live, setLive] = useState(true);

  // load reads these through refs so its identity follows only the repo (the parent passes new callbacks each render).
  const wtRef = useRef(wt);
  wtRef.current = wt;
  const onNotifyRef = useRef(onNotify);
  onNotifyRef.current = onNotify;
  const onWorktreeRef = useRef(onWorktree);
  onWorktreeRef.current = onWorktree;
  const load = useCallback(
    async (wake = false) => {
      setLoading(true);
      setError(null);
      try {
        const st = await api.gitStatus(repo, wake);
        setStatus(st);
        setNoRepo(false);
        setAsleepGate(false);
      } catch (err) {
        if (err instanceof APIError && err.code === "box_asleep") {
          setAsleepGate(true);
        } else if (wtRef.current && err instanceof APIError && err.status === 404) {
          // The worktree was removed (from a terminal, say): back to the main checkout.
          onNotifyRef.current(`The worktree ${wtRef.current} is gone`);
          onWorktreeRef.current(undefined);
        } else if (err instanceof APIError && err.status === 404 && err.code === "git_failed") {
          setAsleepGate(false);
          setNoRepo(true);
        } else {
          setError(errText(err, "Failed to read git status"));
        }
      } finally {
        setLoading(false);
      }
    },
    [repo],
  );

  const lastUse = useRef(Date.now());
  useEffect(() => {
    const touch = () => {
      lastUse.current = Date.now();
    };
    window.addEventListener("pointerdown", touch);
    window.addEventListener("keydown", touch);
    window.addEventListener("scroll", touch, true);
    return () => {
      window.removeEventListener("pointerdown", touch);
      window.removeEventListener("keydown", touch);
      window.removeEventListener("scroll", touch, true);
    };
  }, []);
  const statusRef = useRef(status);
  statusRef.current = status;
  const busyRef = useRef(busy);
  busyRef.current = busy;
  useEffect(() => {
    if (boxState !== "running") return;
    const tick = () => {
      const fresh = Date.now() - lastUse.current < 10 * 60 * 1000;
      setLive(fresh);
      if (!fresh || document.visibilityState !== "visible" || busyRef.current || !statusRef.current) return;
      api
        .gitStatus(repo)
        .then((st) => {
          // Only a real change re-renders (and refetches the diff).
          if (JSON.stringify(st) !== JSON.stringify(statusRef.current)) setStatus(st);
        })
        .catch(() => {});
    };
    const timer = window.setInterval(tick, 4000);
    return () => window.clearInterval(timer);
  }, [repo, boxState]);

  useEffect(() => {
    if (boxState === "running") {
      setAsleepGate(false);
      void load(false);
    } else {
      setAsleepGate(true);
    }
  }, [boxState, load]);

  return { status, setStatus, loading, error, noRepo, asleepGate, live, load };
}

/** usePullRequest follows the pull request for a branch. It comes from gh in the
 * box, which takes a second or more: the server's remembered answer shows at
 * once, and a fresh one replaces it. loadPR(branch, true) asks again. */
function usePullRequest(repo: GitRepo, branch: string | undefined) {
  const [pr, setPr] = useState<PullRequestStatus | null>(null);
  const [prError, setPrError] = useState<string | null>(null);
  // Until the first answer for this branch, the PR button waits rather than
  // saying "Open PR" and then turning into "View PR".
  const [prLoading, setPrLoading] = useState(true);
  const prFor = useRef<string | undefined>(undefined);
  const loadPR = useCallback(
    (branch: string | undefined, fresh = false) => {
      prFor.current = branch;
      if (!branch) {
        setPr(null);
        setPrLoading(false);
        return;
      }
      const apply = (r: { pr: PullRequestStatus | null; error?: string | undefined }) => {
        if (prFor.current !== branch) return; // switched branches meanwhile
        setPr(r.pr);
        setPrError(r.error || null);
        setPrLoading(false);
      };
      api
        .gitPR(repo, branch, !fresh)
        .then((r) => {
          apply(r);
          return r.cached ? api.gitPR(repo, branch, false).then(apply) : undefined;
        })
        .catch(() => {
          if (prFor.current === branch) setPrLoading(false);
        });
    },
    [repo],
  );
  useEffect(() => {
    loadPR(branch);
  }, [branch, loadPR]);
  return { pr, prError, prLoading, loadPR };
}

type StashOp = "stash-pop" | "stash-apply" | "stash-drop";

/** The checkout's stashes, read again after every status change (a stash, a pop, a checkout). */
function useStashes(repo: GitRepo, status: GitStatus | null) {
  const [stashes, setStashes] = useState<GitStash[]>([]);
  useEffect(() => {
    if (!status) return;
    api
      .gitStashes(repo)
      .then(setStashes)
      .catch(() => setStashes([]));
  }, [repo, status]);
  return stashes;
}

function StashList({
  stashes,
  status,
  busy,
  selected,
  onSelect,
  onRun,
}: {
  stashes: GitStash[];
  status: GitStatus | null;
  busy: boolean;
  /** The stash shown, if any. */
  selected: number | undefined;
  onSelect: (index: number) => void;
  onRun: (op: StashOp, index: number, done: string) => void;
}) {
  if (stashes.length === 0) return null;
  return (
    <div className="border-t-2 border-bg pb-1.5">
      <div className="flex min-h-10 items-center gap-1 px-3 text-ui-meta text-ink-3">
        Stashes <span className="font-mono">{stashes.length}</span>
      </div>
      {stashes.map((st) => {
        const active = selected === st.index;
        const label = st.message.replace(/^(On|WIP on) [^:]+: /, "");
        return (
          <div key={st.index} className={`group flex items-center gap-2 pr-2 ${active ? "bg-surface-3" : "hover:bg-surface-2"}`}>
            <button
              type="button"
              onClick={() => onSelect(st.index)}
              title={st.message}
              className="flex min-w-0 flex-1 items-center gap-2.5 py-2 pl-3 text-left"
            >
              <span className="w-4 shrink-0 text-center font-mono text-ui-caption text-ink-3">{st.index}</span>
              <span className="min-w-0 flex-1 truncate text-ui-meta text-ink">{label}</span>
              <span className="shrink-0 font-mono text-ui-caption text-ink-3">{ago(st.time)}</span>
            </button>
            <span className="flex shrink-0 items-center gap-0.5">
              {(
                [
                  ["stash-pop", "Pop", "Apply and remove from the list"],
                  ["stash-apply", "Apply", "Apply and keep it in the list"],
                ] as const
              ).map(([op, label2, title]) => (
                <button
                  key={op}
                  type="button"
                  title={title}
                  disabled={busy || !!status?.operation}
                  onClick={() => onRun(op, st.index, op === "stash-pop" ? "Popped the stash" : "Applied the stash")}
                  className="inline-flex h-6 items-center rounded-[2px] border border-line-2 px-1.5 text-ui-meta text-ink-2 hover:border-line-strong hover:text-ink disabled:opacity-45"
                >
                  {label2}
                </button>
              ))}
              <button
                type="button"
                title="Drop: delete this stash"
                disabled={busy}
                onClick={() => {
                  if (window.confirm(`Drop stash ${st.index} (${label})? Its changes are deleted.`)) {
                    onRun("stash-drop", st.index, "Dropped the stash");
                  }
                }}
                className="inline-flex h-6 w-6 items-center justify-center rounded-[2px] text-ink-2 hover:bg-err-bg hover:text-err disabled:opacity-45"
              >
                <Trash className="h-5 w-5" />
              </button>
            </span>
          </div>
        );
      })}
    </div>
  );
}

/** CommitBox commits what's staged, or amends or undoes the last commit while it
 * isn't pushed. */
function CommitBox({
  repo,
  status,
  staged,
  busy,
  run,
}: {
  repo: GitRepo;
  status: GitStatus | null;
  /** How many files are staged. */
  staged: number;
  busy: string | null;
  run: (op: GitAction, body?: Parameters<typeof api.gitAction>[2], done?: string) => Promise<boolean>;
}) {
  const [summary, setSummary] = useState("");
  const [description, setDescription] = useState("");
  const [amend, setAmend] = useState(false);
  // The last commit's message, as amending filled it in.
  const [filled, setFilled] = useState("");
  const message = joinMessage(summary, description);
  // Amending with no message keeps the one it has.
  const ready = amend ? !!summary.trim() || !message : !!summary.trim() && staged > 0;
  const clear = () => {
    setSummary("");
    setDescription("");
  };
  const commit = async () => {
    if (!ready) return;
    if (await run(amend ? "amend" : "commit", { message }, amend ? "Amended the last commit" : "Committed")) {
      clear();
      setAmend(false);
    }
  };
  const toggleAmend = async (on: boolean) => {
    setAmend(on);
    if (!on) {
      if (message === filled) clear();
      return;
    }
    if (message || !status?.commit) return;
    try {
      const last = splitMessage((await api.gitCommit(repo, status.commit)).message);
      setSummary((typed) => typed || last.summary);
      setDescription((typed) => typed || last.description);
      setFilled(joinMessage(last.summary, last.description));
    } catch {
      // Left empty, which keeps the message.
    }
  };
  const undoCommit = () => {
    if (window.confirm(`Undo "${status?.head_subject}"? Its changes stay staged; nothing was pushed, so nothing else changes.`)) {
      void run("undo-commit", {}, "Undid the last commit");
    }
  };
  const onKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Enter" && (e.ctrlKey || e.metaKey)) {
      e.preventDefault();
      void commit();
    }
  };
  return (
    <div className="shrink-0 space-y-2 rounded-[2px] bg-surface p-3">
      <input
        type="text"
        aria-label="Commit summary"
        value={summary}
        onChange={(e) => setSummary(e.target.value)}
        onKeyDown={onKeyDown}
        placeholder={amend ? "Summary (empty: keep the message)" : staged ? `Summary of ${staged} staged file${staged === 1 ? "" : "s"}` : "Stage files to commit them"}
        className="ui-input w-full"
      />
      <textarea
        rows={3}
        aria-label="Commit description"
        value={description}
        onChange={(e) => setDescription(e.target.value)}
        onKeyDown={onKeyDown}
        placeholder="Description (optional)"
        className="ui-textarea block w-full"
      />
      {status?.head_unpushed && !status.operation && (
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 py-1 text-ui-meta text-ink-2">
          <label className="flex items-center gap-2" title="Add what's staged to the last commit, or change its message">
            <input type="checkbox" checked={amend} disabled={busy !== null} onChange={(e) => void toggleAmend(e.target.checked)} />
            Amend
          </label>
          <button
            type="button"
            disabled={busy !== null}
            title={`Undo "${status.head_subject}"; its changes stay staged`}
            onClick={undoCommit}
            className="hover:text-ink disabled:opacity-45"
          >
            Undo last commit
          </button>
        </div>
      )}
      <button
        type="button"
        title="⌘/Ctrl+Enter"
        disabled={busy !== null || !!status?.operation || !ready}
        onClick={() => void commit()}
        className="ui-button-primary block w-full truncate border border-cta px-4 disabled:opacity-40"
      >
        {busy === "commit" || busy === "amend" ? "Saving..." : amend ? "Amend last commit" : status?.branch ? `Commit to ${status.branch}` : "Commit"}
      </button>
    </div>
  );
}

/** DiffPane shows the selection's diff, read again on every status change. A
 * file's unstaged or staged diff can be staged, unstaged or discarded in part. */
function DiffPane({
  repo,
  selection,
  status,
  applyPatch,
  onFileAction,
}: {
  repo: GitRepo;
  selection: Selection;
  status: GitStatus | null;
  applyPatch: (patch: string, target: "index" | "worktree", reverse: boolean, done: string) => Promise<boolean>;
  onFileAction: (path: string, view: InspectView) => void;
}) {
  const [diff, setDiff] = useState<{ text: string; truncated?: boolean | undefined } | null>(null);
  const [copied, setCopied] = useState(false);
  useEffect(() => {
    if (!status || selection.mode === "merge") return;
    let cancelled = false;
    // git's diff against HEAD leaves new files out, so each is read and added.
    const all = async () => {
      const added = status.files.filter((f) => f.kind === "untracked").slice(0, MAX_NEW_FILES);
      const [tracked, ...rest] = await Promise.all([
        api.gitDiff(repo, "all"),
        ...added.map((f) => api.gitDiff(repo, "untracked", f.path).catch(() => ({ diff: "", truncated: false }))),
      ]);
      return { diff: [tracked, ...rest].map((d) => d.diff).join(""), truncated: [tracked, ...rest].some((d) => d.truncated) };
    };
    const req =
      selection.mode === "stash"
        ? api.gitStashDiff(repo, selection.index ?? 0)
        : selection.mode === "all"
          ? all()
          : api.gitDiff(repo, selection.mode, selection.path);
    req
      .then((d) => {
        if (!cancelled) setDiff({ text: d.diff, truncated: d.truncated });
      })
      .catch((err: unknown) => {
        if (!cancelled) setDiff({ text: `# ${errText(err, "Failed to load diff")}` });
      });
    return () => {
      cancelled = true;
    };
  }, [repo, selection, status]);
  const newFiles = selection.mode === "all" ? (status?.files ?? []).filter((f) => f.kind === "untracked").length : 0;
  const copyPatch = async () => {
    if (!diff?.text) return;
    await copyText(diff.text);
    setCopied(true);
    setTimeout(() => setCopied(false), 1800);
  };
  if (selection.mode === "all" && status?.files.length === 0)
    return <div className="rounded-[2px] bg-surface p-3 text-ui-body text-ink-3">No changes since the last commit.</div>;
  const title =
    selection.mode === "all"
      ? `All changes${newFiles > MAX_NEW_FILES ? `, with the first ${MAX_NEW_FILES} of ${newFiles} new files` : ""}`
      : selection.mode === "stash"
        ? `stash@{${selection.index}}`
        : `${selection.path} · ${selection.mode}`;
  return (
    <div className="flex max-h-[75vh] min-w-0 flex-col overflow-hidden rounded-[2px] bg-surface lg:max-h-none lg:min-h-0">
      {!diff ? (
        <SkeletonText lines={8} className="p-3 font-mono" />
      ) : diff.text.trim() ? (
        <DiffViewer
          title={title}
          actions={
            <button type="button" onClick={() => void copyPatch()} className="inline-flex items-center gap-1.5 text-ink-2 hover:text-ink">
              {copied ? <Check className="h-4 w-4 text-ok" /> : <Copy className="h-4 w-4" />}
              {copied ? "Copied" : "Copy patch"}
            </button>
          }
          text={diff.text}
          truncated={diff.truncated}
          repo={repo}
          versions={(f) => versionsForSelection(selection, f)}
          staging={
            (selection.mode === "unstaged" || selection.mode === "staged") && !status?.operation
              ? { kind: selection.mode, apply: applyPatch }
              : undefined
          }
          onFileAction={onFileAction}
        />
      ) : (
        <div className="p-3 text-ui-body text-ink-3">No differences.</div>
      )}
    </div>
  );
}

interface RowAction {
  label: string;
  title?: string | undefined;
  icon?: React.ReactNode;
  danger?: boolean | undefined;
  run: () => void;
}

function Group({
  title,
  files,
  mode,
  code,
  selection,
  onSelect,
  header,
  actions,
  pinned,
}: {
  title: string;
  files: GitFile[];
  mode: DiffMode;
  code?: ((f: GitFile) => string) | undefined;
  selection: Selection;
  onSelect: (mode: DiffMode, path?: string) => void;
  header?: { label: string; run: () => void };
  actions: (f: GitFile) => RowAction[];
  /** Show the row actions all the time, not only on hover (conflicts). */
  pinned?: boolean | undefined;
}) {
  if (files.length === 0) return null;
  return (
    <div className="border-b-2 border-bg pb-1.5 last:border-b-0">
      <div className="flex min-h-10 items-center justify-between px-3">
        <span className="text-ui-meta text-ink-3">
          {title} <span className="font-mono">{files.length}</span>
        </span>
        {header && (
          <button type="button" onClick={header.run} className="text-ui-meta text-ink-2 hover:text-ink">
            {header.label}
          </button>
        )}
      </div>
      {files.map((f) => {
        const active = selection.mode === mode && selection.path === f.path;
        const c = code ? code(f) : f.index + f.worktree;
        return (
          <div
            key={`${mode}:${f.path}`}
            className={`group flex items-center gap-2 pr-3 ${pinned ? "flex-wrap" : ""} ${active ? "bg-surface-3" : "hover:bg-surface-2"}`}
          >
            <button
              type="button"
              onClick={() => onSelect(mode, f.path)}
              title={f.orig_path ? `${f.orig_path} → ${f.path}` : f.path}
              className="flex min-w-0 flex-1 items-center gap-2.5 py-2 pl-3 text-left font-mono text-ui-meta"
            >
              <span className={`min-w-3 shrink-0 text-center font-semibold ${letterColor(c)}`}>{c}</span>
              <span className="truncate text-ink">{f.path}</span>
            </button>
            <span
              className={`flex shrink-0 items-center gap-1 ${
                // Pinned actions (conflicts) get their own line so the name stays readable.
                pinned ? "w-full flex-wrap pb-2 pl-9" : "opacity-100 sm:opacity-0 sm:group-hover:opacity-100 sm:group-focus-within:opacity-100"
              }`}
            >
              {actions(f).map((a) => (
                <button
                  key={a.label}
                  type="button"
                  title={a.title ?? a.label}
                  aria-label={`${a.title ?? a.label} ${f.path}`}
                  onClick={a.run}
                  className={`inline-flex h-7 min-w-7 items-center justify-center rounded-[2px] px-1 text-ui-meta [&>svg]:h-5 [&>svg]:w-5 ${pinned ? "border border-line-2 px-1.5" : ""} ${
                    a.danger ? "text-ink-2 hover:bg-err-bg hover:text-err" : "text-ink-2 hover:bg-surface-3 hover:text-ink"
                  }`}
                >
                  {a.icon ?? a.label}
                </button>
              ))}
            </span>
          </div>
        );
      })}
    </div>
  );
}

function folderName(p: string): string {
  return p.split("/").filter(Boolean).pop() ?? p;
}

/** A menu that closes on an outside click or Escape. */
function useDismiss(open: boolean, close: () => void) {
  const ref = useRef<HTMLDivElement>(null);
  const closeRef = useRef(close);
  closeRef.current = close;
  useEffect(() => {
    if (!open) return;
    const onDown = (e: MouseEvent) => {
      if (ref.current && !ref.current.contains(e.target as Node)) closeRef.current();
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") closeRef.current();
    };
    window.addEventListener("mousedown", onDown);
    window.addEventListener("keydown", onKey);
    return () => {
      window.removeEventListener("mousedown", onDown);
      window.removeEventListener("keydown", onKey);
    };
  }, [open]);
  return ref;
}

/**
 * Which checkout the page shows: the box's main one or a worktree, each on its
 * own branch. Also adds a worktree (for an existing branch or a new one) and
 * removes one; its branch and commits stay.
 */
function WorktreePicker({
  box,
  repo,
  wt,
  worktrees,
  currentBranch,
  disabled,
  onReload,
  onOpen,
  onNotify,
  onError,
}: {
  box: Box;
  /** The repository whose worktrees these are. */
  repo: GitRepo;
  wt?: string | undefined;
  worktrees: GitWorktree[] | null;
  /** The branch checked out where the page is, offered as a starting point. */
  currentBranch?: string | undefined;
  disabled: boolean;
  onReload: () => Promise<GitWorktree[] | null>;
  onOpen: (wt: string | undefined) => void;
  onNotify: (msg: string) => void;
  onError: (msg: string | null) => void;
}) {
  const [open, setOpen] = useState(false);
  const [adding, setAdding] = useState(false);
  const [query, setQuery] = useState("");
  const [branches, setBranches] = useState<GitBranch[] | null>(null);
  const [working, setWorking] = useState(false);
  const ref = useDismiss(open, () => setOpen(false));

  useEffect(() => {
    if (!open) return;
    setAdding(false);
    void onReload();
  }, [open, onReload]);
  useEffect(() => {
    if (!adding) return;
    setQuery("");
    setBranches(null);
    api
      .gitBranches(repo)
      .then(setBranches)
      .catch(() => setBranches([]));
  }, [adding, repo]);

  const extra = (worktrees ?? []).filter((w) => !w.main).length;
  const openWorktree = (w: GitWorktree) => {
    setOpen(false);
    onOpen(w.main ? undefined : w.path);
  };
  const byAbs = (abs?: string) => (abs ? (worktrees ?? []).find((w) => w.abs === abs) : undefined);

  const add = async (branch: string, create: boolean, from?: string) => {
    setWorking(true);
    onError(null);
    try {
      const r = await api.addGitWorktree(repo, { branch, create, from });
      onNotify(`Worktree for ${branch} at /workspace/${r.path}`);
      setOpen(false);
      onOpen(r.path);
    } catch (err) {
      onError(errText(err, "Couldn't add the worktree"));
    } finally {
      setWorking(false);
    }
  };

  const remove = async (w: GitWorktree) => {
    const keep = w.branch ? ` The branch ${w.branch} and its commits stay.` : "";
    const msg = w.prunable
      ? `Forget the worktree ${w.path}? Its folder is already gone.`
      : w.changes > 0
        ? `Remove the worktree ${w.path}? Its ${w.changes} uncommitted change${w.changes === 1 ? " is" : "s are"} deleted.${keep} Threads running there lose their folder.`
        : `Remove the worktree ${w.path}?${keep} Threads running there lose their folder.`;
    if (!window.confirm(msg)) return;
    setWorking(true);
    onError(null);
    try {
      await api.removeGitWorktree(repo, { path: w.path, force: w.changes > 0 });
      onNotify(`Removed ${w.path}`);
      await onReload();
      if (wt === w.path) {
        setOpen(false);
        onOpen(undefined);
      }
    } catch (err) {
      onError(errText(err, "Couldn't remove the worktree"));
    } finally {
      setWorking(false);
    }
  };

  const q = query.trim();
  // New branches start from origin's copy of the base when there is one: the
  // local base may be behind.
  const localBase = (branches ?? []).find((b) => !b.remote && b.name === box.base);
  const remoteBase =
    localBase?.upstream || ((branches ?? []).some((b) => b.remote && b.name === `origin/${box.base}`) ? `origin/${box.base}` : box.base);
  const matches = (branches ?? [])
    .filter((b) => b.name.toLowerCase().includes(q.toLowerCase()))
    .filter((b) => !(b.remote && (branches ?? []).some((l) => !l.remote && l.name === b.name.replace(/^[^/]+\//, ""))))
    .sort((a, b) => (!!a.remote !== !!b.remote ? (a.remote ? 1 : -1) : a.name.localeCompare(b.name)));
  const exists = (branches ?? []).some((b) => b.name === q || (b.remote && b.name.replace(/^[^/]+\//, "") === q));
  const row = "flex w-full items-center gap-2 px-4 text-left disabled:opacity-45";

  return (
    <div ref={ref} className="relative">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        aria-haspopup="menu"
        aria-expanded={open}
        title="The checkout this page shows: the box's main one or a worktree"
        className={`group inline-flex h-11 items-center gap-1.5 rounded-[2px] border px-3 text-ui-body font-medium text-ink-2 hover:border-line-2 hover:bg-bg hover:text-ink ${open ? "border-line-2 bg-bg" : "border-transparent"}`}
      >
        <Folder className="h-6 w-6" />
        <span className="max-w-[200px] truncate">{wt ? folderName(wt) : "Main checkout"}</span>
        {!wt && extra > 0 && <span className="font-mono text-ui-caption text-ink-3">+{extra}</span>}
        <ChevronDown className="h-4 w-4 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
      </button>
      {open && (
        <div className="absolute top-full left-0 sm:right-0 sm:left-auto z-30 mt-1 w-[min(380px,calc(100vw-32px))] rounded-[2px] border border-line-2 bg-bg font-sans shadow-lg">
          {adding ? (
            <>
              <div className="border-b border-line p-2">
                <input
                  autoFocus
                  value={query}
                  disabled={working}
                  onChange={(e) => setQuery(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" && q && !exists) {
                      e.preventDefault();
                      void add(q, true, remoteBase);
                    }
                  }}
                  placeholder="Branch for the new worktree"
                  aria-label="Branch for the new worktree"
                  className="ui-input w-full"
                />
                <p className="mt-1.5 px-1 text-ui-meta text-ink-3">
                  A second checkout under /workspace/.hutch/worktrees, sharing the repository. Dependencies aren't installed there yet.
                </p>
              </div>
              <div className="max-h-[300px] overflow-auto py-1">
                {q && !exists && (
                  <>
                    {[remoteBase, currentBranch]
                      .filter((f, i, all): f is string => !!f && all.indexOf(f) === i)
                      .map((from) => (
                        <button key={from} type="button" disabled={working} onClick={() => void add(q, true, from)} className={`${row} items-start py-2 hover:bg-surface-2`}>
                          <Plus className="mt-0.5 h-5 w-5 shrink-0 text-ink-2" />
                          <span className="min-w-0">
                            <span className="block truncate text-ui-meta text-ink">
                              Create <span className="font-mono">{q}</span>
                            </span>
                            <span className="block text-ui-meta text-ink-3">from {from}</span>
                          </span>
                        </button>
                      ))}
                  </>
                )}
                {branches === null ? (
                  <SkeletonText lines={4} label="Loading branches" className="px-4 py-3" />
                ) : (
                  matches.map((b) => {
                    const there = byAbs(b.worktree);
                    return (
                      <button
                        key={b.name}
                        type="button"
                        disabled={working}
                        title={there ? `Already checked out in ${there.main ? "the main checkout" : there.path}; open it` : undefined}
                        onClick={() => (there ? openWorktree(there) : void add(b.remote ? b.name.replace(/^[^/]+\//, "") : b.name, false))}
                        className={`${row} h-11 hover:bg-surface-2`}
                      >
                        <Branch className="h-4 w-4 shrink-0 text-ink-3" />
                        <span className={`min-w-0 flex-1 truncate font-mono text-ui-meta ${b.remote ? "text-ink-2" : "text-ink"}`}>{b.name}</span>
                        <span className="shrink-0 text-ui-caption text-ink-3">
                          {there ? `in ${there.main ? "main checkout" : folderName(there.path)}` : b.remote ? "on origin" : ""}
                        </span>
                      </button>
                    );
                  })
                )}
              </div>
              <div className="border-t border-line px-4 py-2">
                <button type="button" onClick={() => setAdding(false)} className="text-ui-meta text-ink-2 hover:text-ink">
                  Back to worktrees
                </button>
              </div>
            </>
          ) : (
            <>
              <div role="menu" className="max-h-[320px] overflow-auto py-1">
                {worktrees === null ? (
                  <SkeletonText lines={2} label="Loading worktrees" className="px-4 py-3" />
                ) : (
                  worktrees.map((w) => {
                    const here = w.main ? !wt : wt === w.path;
                    const state = w.prunable || w.changes < 0 ? "folder missing" : w.changes > 0 ? `${w.changes} changed` : "clean";
                    return (
                      <div key={w.abs} className={`group flex items-center gap-1 pr-2 ${here ? "bg-surface-3" : "hover:bg-surface-2"}`}>
                        <button
                          type="button"
                          role="menuitem"
                          disabled={w.outside || w.prunable || working}
                          title={w.outside ? `${w.abs} is outside /workspace, so it isn't shown here` : w.abs}
                          onClick={() => openWorktree(w)}
                          className="flex min-w-0 flex-1 items-center gap-2 py-2 pl-4 text-left disabled:opacity-60"
                        >
                          {here ? <Check className="h-4 w-4 shrink-0 text-accent-ink" /> : <span className="w-4 shrink-0" />}
                          <span className="min-w-0 flex-1">
                            <span className="block truncate text-ui-body text-ink">{w.main ? "Main checkout" : w.outside ? w.abs : folderName(w.path)}</span>
                            <span className="block truncate font-mono text-ui-meta text-ink-3">
                              {w.detached ? `detached at ${w.head?.slice(0, 7)}` : w.branch} · {w.outside ? "outside /workspace" : state}
                              {w.locked ? " · locked" : ""}
                            </span>
                          </span>
                        </button>
                        {!w.main && !w.outside && (
                          <button
                            type="button"
                            disabled={working || disabled}
                            title={w.prunable ? "Forget this worktree" : "Remove this worktree"}
                            aria-label={`Remove the worktree ${w.path}`}
                            onClick={() => void remove(w)}
                            className={`inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-[2px] text-ink-2 hover:bg-err-bg hover:text-err disabled:opacity-45 ${
                              here ? "" : "sm:opacity-0 sm:group-hover:opacity-100 sm:group-focus-within:opacity-100"
                            }`}
                          >
                            <Trash className="h-5 w-5" />
                          </button>
                        )}
                      </div>
                    );
                  })
                )}
              </div>
              <button
                type="button"
                disabled={disabled || working}
                onClick={() => setAdding(true)}
                className={`${row} h-11 border-t border-line hover:bg-surface-2`}
              >
                <Plus className="h-4 w-4 text-ink-2" />
                <span className="text-ui-body text-ink">New worktree…</span>
              </button>
            </>
          )}
        </div>
      )}
    </div>
  );
}

/** Start an agent (or a shell) in this worktree, in the console. */
function AgentHere({ agents, onStart }: { agents: string[]; onStart: (agent: string | undefined) => Promise<void> }) {
  const [open, setOpen] = useState(false);
  const [starting, setStarting] = useState(false);
  const ref = useDismiss(open, () => setOpen(false));
  const start = async (agent?: string) => {
    setStarting(true);
    try {
      await onStart(agent);
      setOpen(false);
    } finally {
      setStarting(false);
    }
  };
  return (
    <div ref={ref} className="relative">
      <button
        type="button"
        aria-haspopup="menu"
        aria-expanded={open}
        title="Start a thread in this worktree"
        onClick={() => setOpen((v) => !v)}
        className={`group inline-flex h-11 items-center gap-1.5 rounded-[2px] border px-3 text-ui-body font-medium text-ink-2 hover:border-line-2 hover:bg-bg hover:text-ink ${open ? "border-line-2 bg-bg" : "border-transparent"}`}
      >
        <Terminal className="h-6 w-6" />
        {starting ? "Starting..." : "Start here"}
        <ChevronDown className="h-4 w-4 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
      </button>
      {open && (
        <div role="menu" className="absolute top-full left-0 z-30 mt-1 w-[220px] sm:right-0 sm:left-auto rounded-[2px] border border-line-2 bg-bg py-1 font-sans shadow-lg">
          {agents.map((a) => (
            <button key={a} type="button" role="menuitem" disabled={starting} onClick={() => void start(a)} className="flex h-11 w-full items-center gap-2.5 px-4 text-left text-ui-body text-ink hover:bg-surface-2 disabled:opacity-45">
              <AgentIcon agent={a} className="h-5 w-5" />
              {agentLabel(a)}
            </button>
          ))}
          <button type="button" role="menuitem" disabled={starting} onClick={() => void start(undefined)} className="flex h-11 w-full items-center gap-2.5 px-4 text-left text-ui-body text-ink hover:bg-surface-2 disabled:opacity-45">
            <Terminal className="h-4 w-4" />
            Shell
          </button>
        </div>
      )}
    </div>
  );
}

/** "[ahead 1, behind 2]" and friends, as the picker shows them. */
function trackInfo(b: GitBranch): { text: string; warn: boolean } {
  if (!b.upstream) return { text: "not pushed", warn: false };
  if (b.track === "[gone]") return { text: "upstream gone", warn: true };
  const ahead = /ahead (\d+)/.exec(b.track ?? "")?.[1];
  const behind = /behind (\d+)/.exec(b.track ?? "")?.[1];
  const parts = [ahead ? `↑${ahead}` : "", behind ? `↓${behind}` : ""].filter(Boolean);
  return { text: parts.join(" "), warn: !!behind };
}

type PickerItem = { kind: "branch"; branch: GitBranch } | { kind: "create"; name: string };

/** Find a branch to switch to, or create one from the current branch, in one field. */
function BranchPicker({
  repo,
  worktrees,
  here,
  onOpenWorktree,
  current,
  label,
  disabled,
  onSwitch,
  onCreate,
  onCheckoutRemote,
  onRename,
  onDelete,
}: {
  repo: GitRepo;
  worktrees: GitWorktree[] | null;
  /** This checkout's folder, to tell branches checked out elsewhere. */
  here?: string | undefined;
  onOpenWorktree: (wt: string | undefined) => void;
  current?: string | undefined;
  label: string;
  disabled: boolean;
  onSwitch: (name: string) => Promise<boolean>;
  onCreate: (name: string) => Promise<boolean>;
  onCheckoutRemote: (name: string) => Promise<boolean>;
  onRename: (name: string, to: string) => Promise<boolean>;
  onDelete: (name: string) => Promise<boolean>;
}) {
  const [open, setOpen] = useState(false);
  const [reloadSeq, setReloadSeq] = useState(0);
  const [query, setQuery] = useState("");
  const [branches, setBranches] = useState<GitBranch[] | null>(null);
  const [active, setActive] = useState(0);
  const rootRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (!open) return;
    void api
      .gitBranches(repo)
      .then(setBranches)
      .catch(() => setBranches([]));
  }, [open, repo, reloadSeq]);

  useEffect(() => {
    if (!open) return;
    setQuery("");
    setActive(0);
    setBranches(null);
    const onDown = (e: MouseEvent) => {
      if (rootRef.current && !rootRef.current.contains(e.target as Node)) setOpen(false);
    };
    window.addEventListener("mousedown", onDown);
    return () => window.removeEventListener("mousedown", onDown);
  }, [open, repo]);

  const items = useMemo<PickerItem[]>(() => {
    const q = query.trim();
    const list = [...(branches ?? [])]
      .filter((b) => b.name.toLowerCase().includes(q.toLowerCase()))
      .sort((a, b) => {
        // The current branch, then local branches, then origin's.
        if (a.name === current) return -1;
        if (b.name === current) return 1;
        if (!!a.remote !== !!b.remote) return a.remote ? 1 : -1;
        return a.name.localeCompare(b.name);
      })
      .map((b): PickerItem => ({ kind: "branch", branch: b }));
    if (q && !(branches ?? []).some((b) => b.name === q)) list.push({ kind: "create", name: q });
    return list;
  }, [branches, query, current]);

  useEffect(() => {
    setActive((i) => Math.min(i, Math.max(0, items.length - 1)));
  }, [items.length]);

  const close = () => {
    setOpen(false);
    triggerRef.current?.focus();
  };

  // A branch checked out in another worktree opens there; git won't check it out twice.
  const elsewhere = (b: GitBranch) =>
    b.worktree && b.worktree !== here ? (worktrees ?? []).find((w) => w.abs === b.worktree && !w.outside) : undefined;

  const choose = async (item: PickerItem) => {
    if (item.kind === "branch") {
      if (item.branch.name === current) return close();
      const there = elsewhere(item.branch);
      if (there) {
        setOpen(false);
        return onOpenWorktree(there.main ? undefined : there.path);
      }
      const ok = item.branch.remote ? await onCheckoutRemote(item.branch.name) : await onSwitch(item.branch.name);
      if (ok) close();
    } else if (await onCreate(item.name)) {
      close();
    }
  };

  return (
    <div ref={rootRef} className="relative">
      <button
        ref={triggerRef}
        type="button"
        onClick={() => setOpen((v) => !v)}
        aria-haspopup="listbox"
        aria-expanded={open}
        className={`group -ml-2 inline-flex h-8 items-center gap-2 rounded-[2px] px-2 font-mono text-ui-section font-medium text-ink hover:bg-surface-2 ${open ? "bg-surface-2" : ""}`}
      >
        <Branch className="h-5 w-5 shrink-0 text-ink-2" />
        <span className="max-w-[230px] truncate sm:max-w-[420px]">{label}</span>
        <ChevronDown className="h-5 w-5 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
      </button>
      {open && (
        <div className="absolute top-full left-0 z-30 mt-1 w-[min(340px,calc(100vw-32px))] rounded-[2px] border border-line-2 bg-bg font-sans shadow-lg">
          <div className="relative border-b border-line p-2">
            <Search className="pointer-events-none absolute top-1/2 left-4.5 h-5 w-5 -translate-y-1/2 text-ink-3" />
            <input
              autoFocus
              value={query}
              disabled={disabled}
              onChange={(e) => {
                setQuery(e.target.value);
                setActive(0);
              }}
              onKeyDown={(e) => {
                if (e.key === "ArrowDown") {
                  e.preventDefault();
                  setActive((i) => Math.min(i + 1, items.length - 1));
                } else if (e.key === "ArrowUp") {
                  e.preventDefault();
                  setActive((i) => Math.max(i - 1, 0));
                } else if (e.key === "Enter") {
                  e.preventDefault();
                  const item = items.at(active);
                  if (item) void choose(item);
                } else if (e.key === "Escape") {
                  e.preventDefault();
                  close();
                }
              }}
              placeholder="Find or create a branch"
              aria-label="Find or create a branch"
              className="ui-input w-full pl-9.5"
            />
          </div>
          <div role="listbox" className="max-h-[280px] overflow-auto py-1">
            {branches === null ? (
              <SkeletonText lines={4} label="Loading branches" className="px-3 py-3" />
            ) : items.length === 0 ? (
              <div className="px-3 py-2 text-ui-meta text-ink-3">No branches match.</div>
            ) : (
              items.map((item, i) => {
                const hot = i === active;
                if (item.kind === "create") {
                  return (
                    <button
                      key="create"
                      type="button"
                      role="option"
                      aria-selected={hot}
                      disabled={disabled}
                      onMouseEnter={() => setActive(i)}
                      onClick={() => void choose(item)}
                      className={`flex w-full items-start gap-2 border-t border-line px-3 py-2 text-left disabled:opacity-45 ${hot ? "bg-surface-2" : ""}`}
                    >
                      <Plus className="mt-0.5 h-5 w-5 text-ink-2" />
                      <span className="min-w-0">
                        <span className="block truncate text-ui-meta text-ink">
                          Create branch <span className="font-mono">{item.name}</span>
                        </span>
                        <span className="block text-ui-meta text-ink-3">
                          from {current ?? "HEAD"}; uncommitted changes come along
                        </span>
                      </span>
                    </button>
                  );
                }
                const b = item.branch;
                const isCurrent = b.name === current;
                const there = elsewhere(b);
                const track = b.remote
                  ? { text: "on origin", warn: false }
                  : there
                    ? { text: `in ${there.main ? "main checkout" : folderName(there.path)}`, warn: false }
                    : b.worktree && b.worktree !== here
                      ? { text: "in another worktree", warn: false }
                      : trackInfo(b);
                const prev = i > 0 ? items[i - 1] : undefined;
                const firstRemote = b.remote && !(prev?.kind === "branch" && prev.branch.remote);
                return (
                  <div key={b.name}>
                    {firstRemote && (
                      <div className="border-t border-line px-4 pt-2 pb-1 text-ui-caption tracking-wide text-ink-3 uppercase">
                        Only on origin
                      </div>
                    )}
                    <div
                      onMouseEnter={() => setActive(i)}
                      className={`group flex h-11 w-full items-center gap-2 px-4 ${hot ? "bg-surface-2" : ""}`}
                    >
                      <button
                        type="button"
                        role="option"
                        aria-selected={hot}
                        aria-current={isCurrent}
                        disabled={disabled}
                        title={
                          b.remote
                            ? `Check out ${b.name} as a local branch tracking it`
                            : there
                              ? `Checked out in ${there.main ? "the main checkout" : there.path}; open it there`
                              : undefined
                        }
                        onClick={() => void choose(item)}
                        className="flex min-w-0 flex-1 items-center gap-2 text-left disabled:opacity-45"
                      >
                        {isCurrent ? <Check className="h-4 w-4 text-accent-ink" /> : <span className="w-4 shrink-0" />}
                        <span className={`min-w-0 flex-1 truncate font-mono text-ui-meta ${isCurrent ? "font-medium text-ink" : b.remote ? "text-ink-2" : "text-ink"}`}>
                          {b.name}
                        </span>
                        {track.text && (
                          <span className={`shrink-0 font-mono text-ui-caption ${track.warn ? "text-warn" : "text-ink-3"}`}>{track.text}</span>
                        )}
                      </button>
                      {!b.remote && (
                        <span className={`${hot ? "flex" : "hidden group-focus-within:flex"} shrink-0 items-center gap-0.5`}>
                          <button
                            type="button"
                            disabled={disabled}
                            title={`Rename ${b.name}`}
                            onClick={() =>
                              void (async () => {
                                const to = window.prompt(`Rename ${b.name} to:`, b.name)?.trim();
                                if (to && to !== b.name && (await onRename(b.name, to))) setReloadSeq((n) => n + 1);
                              })()
                            }
                            className="inline-flex h-7 items-center rounded-[2px] px-1.5 font-mono text-ui-caption text-ink-2 hover:bg-surface-3 hover:text-ink"
                          >
                            mv
                          </button>
                          {!isCurrent && (
                            <button
                              type="button"
                              disabled={disabled}
                              title={`Delete the local branch ${b.name}`}
                              onClick={() =>
                                void (async () => {
                                  if (await onDelete(b.name)) setReloadSeq((n) => n + 1);
                                })()
                              }
                              className="inline-flex h-7 w-7 items-center justify-center rounded-[2px] text-ink-2 hover:bg-err-bg hover:text-err"
                            >
                              <Trash className="h-5 w-5" />
                            </button>
                          )}
                        </span>
                      )}
                    </div>
                  </div>
                );
              })
            )}
          </div>
        </div>
      )}
    </div>
  );
}

/** Branch and tag labels from git's decoration, without HEAD's arrow. */
function refLabels(refs?: string[]): { label: string; head: boolean; remote: boolean }[] {
  return (refs ?? []).map((r) => {
    const head = r.startsWith("HEAD -> ");
    const label = head ? r.slice("HEAD -> ".length) : r.replace(/^tag: /, "tag ");
    return { label, head, remote: label.includes("/") && /^(origin|upstream)\//.test(label) };
  });
}

/** Commits from HEAD, newest first, fifty at a time. */
function HistoryList({
  repo,
  refreshKey,
  selected,
  onSelect,
  compareBase,
  onCompare,
  onCancelCompare,
}: {
  repo: GitRepo;
  refreshKey: string | null;
  selected: string | null;
  /** auto: the list chose its newest commit itself, not the user. */
  onSelect: (sha: string, auto?: boolean) => void;
  /** Picking the second commit of a comparison with this one. */
  compareBase: string | null;
  onCompare: (older: string, newer: string) => void;
  onCancelCompare: () => void;
}) {
  const [commits, setCommits] = useState<GitCommit[] | null>(null);
  const [more, setMore] = useState(false);
  const [loadingMore, setLoadingMore] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // Which branch's history: "" is the current one; others are for cherry-picking from.
  const [ref, setRef] = useState("");
  const [branches, setBranches] = useState<GitBranch[]>([]);
  const lastBranchKey = useRef<{ repo: GitRepo; key: string | null } | null>(null);
  useEffect(() => {
    const prev = lastBranchKey.current;
    lastBranchKey.current = { repo, key: refreshKey };
    // Avoid re-fetching when the first status arrives for the same repo.
    if (prev && prev.repo === repo && prev.key === null && refreshKey !== null) return;
    api
      .gitBranches(repo)
      .then(setBranches)
      .catch(() => setBranches([]));
  }, [repo, refreshKey]);

  // The log effect reads the selection and callback as they were when it started; it must not re-run when they change.
  const selectedRef = useRef(selected);
  selectedRef.current = selected;
  const onSelectRef = useRef(onSelect);
  onSelectRef.current = onSelect;
  const lastLogTarget = useRef<{ repo: GitRepo; ref: string; key: string | null } | null>(null);
  useEffect(() => {
    const prev = lastLogTarget.current;
    const switched = !prev || prev.repo !== repo || prev.ref !== ref;
    lastLogTarget.current = { repo, ref, key: refreshKey };
    // When the initial status arrives for the same repo/ref, don't cancel or double-fetch the initial log.
    if (!switched && prev.key === null && refreshKey !== null) return;
    let cancelled = false;
    const selectedAtStart = selectedRef.current;
    const onSelectAtStart = onSelectRef.current;
    if (switched) setCommits(null);
    api
      .gitLog(repo, 0, 50, undefined, ref || undefined)
      .then((r) => {
        if (cancelled) return;
        setCommits(r.commits);
        setMore(r.more);
        setError(null);
        if (!selectedAtStart && r.commits[0]) onSelectAtStart(r.commits[0].sha, true);
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(errText(err, "Failed to load history"));
      });
    return () => {
      cancelled = true;
    };
    // Reload when the status changes (a commit, a pull, a branch switch).
  }, [repo, refreshKey, ref]);

  const loadMore = async () => {
    if (!commits) return;
    setLoadingMore(true);
    try {
      const r = await api.gitLog(repo, commits.length, 50, undefined, ref || undefined);
      setCommits([...commits, ...r.commits]);
      setMore(r.more);
    } catch (err) {
      setError(errText(err, "Failed to load more"));
    } finally {
      setLoadingMore(false);
    }
  };

  const picker = (
    <div className="shrink-0 bg-surface p-3">
    <PixelSelect
      ariaLabel="Branch whose history to show"
      value={ref}
      onChange={setRef}
      icon={<Branch />}
      options={[
        { value: "", label: "Current branch" },
        ...branches.map((b) => ({ value: b.name, label: b.remote ? `${b.name} (origin only)` : b.name })),
      ]}
    />
    </div>
  );
  if (error)
    return (
      <>
        {picker}
        <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2.5 text-ui-meta text-err">{error}</div>
      </>
    );
  if (!commits)
    return (
      <>
        {picker}
        <div className="rounded-[2px] bg-surface">
          <SkeletonList rows={5} rowClassName="px-3 py-3" />
        </div>
      </>
    );
  if (commits.length === 0)
    return (
      <>
        {picker}
        <div className="rounded-[2px] bg-surface p-3.5 text-ui-meta text-ink-3">No commits yet.</div>
      </>
    );

  return (
    <>
    {picker}
    <div className="max-h-[50vh] overflow-auto rounded-[2px] bg-surface lg:max-h-none lg:min-h-0 lg:flex-1">
      {compareBase && (
        <div className="sticky top-0 z-10 flex items-center justify-between gap-2 border-b border-accent-line bg-accent-bg px-3 py-2 text-ui-meta text-ink">
          <span>
            Pick a commit to compare with <span className="font-mono">{compareBase.slice(0, 7)}</span>
          </span>
          <button type="button" onClick={onCancelCompare} className="text-ink-2 hover:text-ink">
            Cancel
          </button>
        </div>
      )}
      {commits.map((c, idx) => {
        const active = c.sha === selected || c.sha === compareBase;
        return (
          <button
            key={c.sha}
            type="button"
            onClick={() => {
              if (compareBase && c.sha !== compareBase) {
                // The list is newest first: the one further down is older.
                const baseIdx = commits.findIndex((x) => x.sha === compareBase);
                if (baseIdx < 0 || baseIdx > idx) onCompare(compareBase, c.sha);
                else onCompare(c.sha, compareBase);
                return;
              }
              onSelect(c.sha);
            }}
            className={`block w-full border-b-2 border-bg px-3 py-3 text-left last:border-b-0 ${active ? "bg-surface-3" : "hover:bg-surface-2"}`}
          >
            <div className="flex items-start gap-2">
              <span className="min-w-0 flex-1 truncate text-ui-body text-ink">{c.subject}</span>
              {c.unpushed && (
                <span title="Not on any remote branch yet" className="shrink-0 rounded-[2px] border border-accent-line px-1 font-mono text-ui-caption text-accent-ink">
                  ↑ local
                </span>
              )}
            </div>
            <div className="mt-1 flex flex-wrap items-center gap-x-2 gap-y-1 font-mono text-ui-caption text-ink-3">
              <span className="text-ink-2">{c.short}</span>
              <span className="truncate">{c.author}</span>
              <span title={new Date(c.time * 1000).toLocaleString()}>{ago(c.time)}</span>
              {refLabels(c.refs).map((r) => (
                <span
                  key={r.label}
                  className={`rounded-[2px] border px-1 ${r.head ? "border-accent-line text-accent-ink" : r.remote ? "border-line-2 text-ink-3" : "border-line-strong text-ink-2"}`}
                >
                  {r.label}
                </span>
              ))}
            </div>
          </button>
        );
      })}
      {more && (
        <button
          type="button"
          disabled={loadingMore}
          onClick={() => void loadMore()}
          className="block w-full px-3 py-2.5 text-center text-ui-meta text-ink-2 hover:bg-surface-2 hover:text-ink disabled:opacity-45"
        >
          {loadingMore ? <Loading inline /> : "Load older commits"}
        </button>
      )}
    </div>
    </>
  );
}

/** A commit's message, author, parents and patch. */
function CommitPane({
  repo,
  sha,
  onNotify,
  onFileAction,
  busy,
  onRevert,
  branch,
  onCherryPick,
  onBranchFrom,
  onCompareFrom,
}: {
  repo: GitRepo;
  sha: string | null;
  onNotify: (msg: string) => void;
  onFileAction: (path: string, view: InspectView) => void;
  busy: boolean;
  onRevert: (sha: string, subject: string) => void;
  branch?: string | undefined;
  onCherryPick: (sha: string, subject: string) => void;
  onBranchFrom: (sha: string) => void;
  onCompareFrom: (sha: string) => void;
}) {
  const [detail, setDetail] = useState<GitCommitDetail | null>(null);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (!sha) return;
    let cancelled = false;
    setDetail(null);
    setError(null);
    api
      .gitCommit(repo, sha)
      .then((d) => {
        if (!cancelled) setDetail(d);
      })
      .catch((err: unknown) => {
        if (!cancelled) setError(errText(err, "Failed to load the commit"));
      });
    return () => {
      cancelled = true;
    };
  }, [repo, sha]);

  const frame = "flex max-h-[75vh] min-w-0 flex-col overflow-hidden rounded-[2px] bg-surface lg:max-h-none lg:min-h-0";
  if (!sha) return <div className={`${frame} p-3 text-ui-body text-ink-3`}>Pick a commit.</div>;
  if (error) return <div className={`${frame} p-3 text-ui-body text-err`}>{error}</div>;
  if (!detail)
    return (
      <div className={`${frame} p-3`}>
        <SkeletonText lines={6} />
      </div>
    );

  const [subject = "", ...rest] = detail.message.split("\n");
  const body = rest.join("\n").trim();
  return (
    <div className={frame}>
      <div className="max-h-[35%] shrink-0 overflow-auto border-b-2 border-bg px-3 py-3.5">
        <div className="text-ui-section font-medium text-ink">{subject}</div>
        {body && <pre className="mt-2 font-sans text-ui-body whitespace-pre-wrap text-ink-2">{body}</pre>}
        <div className="mt-3 flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-ui-meta text-ink-3">
          <button
            type="button"
            title="Copy the full hash"
            onClick={() => void copyText(detail.sha).then(() => onNotify("Copied commit hash"))}
            className="inline-flex items-center gap-1 text-ink-2 hover:text-ink"
          >
            <Copy className="h-5 w-5" />
            {detail.sha.slice(0, 12)}
          </button>
          <span title={detail.email}>{detail.author}</span>
          <span>{new Date(detail.time * 1000).toLocaleString()}</span>
          {detail.parents.length > 1 && <span>merge of {detail.parents.map((p) => p.slice(0, 7)).join(" + ")}</span>}
          {detail.parents.length === 0 && <span>first commit</span>}
        </div>
        <div className="mt-3 flex flex-wrap gap-2">
          <button
            type="button"
            disabled={busy}
            title="A new commit that undoes this one"
            onClick={() => onRevert(detail.sha, subject)}
            className="ui-button-secondary px-4 disabled:opacity-45"
          >
            Revert
          </button>
          <button
            type="button"
            disabled={busy || !branch}
            title="Apply this commit's change as a new commit on the current branch"
            onClick={() => onCherryPick(detail.sha, subject)}
            className="ui-button-secondary px-4 disabled:opacity-45"
          >
            Cherry-pick onto {branch ?? "HEAD"}
          </button>
          <button
            type="button"
            disabled={busy}
            onClick={() => onBranchFrom(detail.sha)}
            className="ui-button-secondary px-4 disabled:opacity-45"
          >
            Branch from here
          </button>
          <button
            type="button"
            onClick={() => onCompareFrom(detail.sha)}
            className="ui-button-secondary px-4"
          >
            Compare with…
          </button>
        </div>
      </div>
      {detail.diff.trim() ? (
        <DiffViewer
          text={detail.diff}
          truncated={detail.truncated}
          repo={repo}
          versions={(f) => ({
            before: detail.parents[0] && f.oldPath ? { rev: `${detail.sha}^`, path: f.oldPath } : undefined,
            after: f.newPath ? { rev: detail.sha, path: f.newPath } : undefined,
          })}
          onFileAction={onFileAction}
        />
      ) : (
        <div className="p-3 text-ui-body text-ink-3">No file changes.</div>
      )}
    </div>
  );
}

/** The branch's pull request: state, checks and review, linked to GitHub. */
function PRChip({ pr }: { pr: PullRequestStatus }) {
  const c = pr.checks;
  const state = pr.draft && pr.state === "OPEN" ? "draft" : pr.state.toLowerCase();
  const stateColor = pr.state === "MERGED" ? "text-accent-ink" : pr.state === "CLOSED" ? "text-err" : "text-ok";
  const checksTitle = c.failing?.length ? `Failing: ${c.failing.join(", ")}` : undefined;
  return (
    <a
      href={pr.url}
      target="_blank"
      rel="noopener noreferrer"
      title={pr.title}
      className="inline-flex items-center gap-2 rounded-[2px] border border-line-2 px-2 py-0.5 text-ink-2 hover:border-line-strong hover:text-ink"
    >
      <span className="text-ink">#{pr.number}</span>
      <span className={stateColor}>{state}</span>
      {c.passed + c.failed + c.pending > 0 && (
        <span title={checksTitle} className="flex gap-1.5">
          {c.passed > 0 && <span className="text-ok">✓{c.passed}</span>}
          {c.failed > 0 && <span className="text-err">✗{c.failed}</span>}
          {c.pending > 0 && <span className="text-warn">●{c.pending}</span>}
        </span>
      )}
      {pr.review === "APPROVED" && <span className="text-ok">approved</span>}
      {pr.review === "CHANGES_REQUESTED" && <span className="text-err">changes requested</span>}
    </a>
  );
}

/** Which two versions of a file the working-tree diff compares, by what's selected. */
function versionsForSelection(sel: Selection, f: DiffFile): FileVersions {
  const v = (rev: string, path: string) => (path ? { rev, path } : undefined);
  switch (sel.mode) {
    case "staged":
      return { before: v("HEAD", f.oldPath), after: v("index", f.newPath) };
    case "unstaged":
      return { before: v("index", f.oldPath), after: v("worktree", f.newPath) };
    case "untracked":
      return { after: v("worktree", f.newPath) };
    case "stash":
      return { before: v(`stash@{${sel.index ?? 0}}^1`, f.oldPath), after: v(`stash@{${sel.index ?? 0}}`, f.newPath) };
    default:
      return { before: v("HEAD", f.oldPath), after: v("worktree", f.newPath) };
  }
}

/** Everything that changed from one commit to another. */
function ComparePane({
  repo,
  from,
  to,
  onClose,
  onFileAction,
}: {
  repo: GitRepo;
  from: string;
  to: string;
  onClose: () => void;
  onFileAction: (path: string, view: InspectView) => void;
}) {
  const [diff, setDiff] = useState<{ text: string; truncated?: boolean | undefined } | null>(null);
  const [error, setError] = useState<string | null>(null);
  useEffect(() => {
    let cancelled = false;
    setDiff(null);
    setError(null);
    api
      .gitCompare(repo, from, to)
      .then((d) => !cancelled && setDiff({ text: d.diff, truncated: d.truncated }))
      .catch((err: unknown) => !cancelled && setError(errText(err, "Failed to compare")));
    return () => {
      cancelled = true;
    };
  }, [repo, from, to]);
  return (
    <div className="flex max-h-[75vh] min-w-0 flex-col overflow-hidden rounded-[2px] bg-surface lg:max-h-none lg:min-h-0">
      <div className="flex min-h-10 shrink-0 items-center justify-between gap-3 border-b-2 border-bg px-3">
        <span className="font-mono text-ui-meta text-ink">
          {from.slice(0, 7)} → {to.slice(0, 7)}
        </span>
        <button type="button" onClick={onClose} className="text-ui-meta text-ink-2 hover:text-ink">
          Close comparison
        </button>
      </div>
      {error ? (
        <div className="p-3 text-ui-body text-err">{error}</div>
      ) : !diff ? (
        <div className="p-3 text-ui-body text-ink-3">Comparing...</div>
      ) : diff.text.trim() ? (
        <DiffViewer
          text={diff.text}
          truncated={diff.truncated}
          repo={repo}
          versions={(f) => ({
            before: f.oldPath ? { rev: from, path: f.oldPath } : undefined,
            after: f.newPath ? { rev: to, path: f.newPath } : undefined,
          })}
          onFileAction={onFileAction}
        />
      ) : (
        <div className="p-3 text-ui-body text-ink-3">No differences.</div>
      )}
    </div>
  );
}
