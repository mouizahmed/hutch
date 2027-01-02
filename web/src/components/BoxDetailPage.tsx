import { useCallback, useEffect, useState } from "react";
import { Button, Separator } from "react-aria-components";
import {
  AgentIcon,
  PixelArrowLeft as ArrowLeft,
  PixelChevronDown as ChevronDown,
  PixelChevronRight as ChevronRight,
  PixelCopy as Copy,
  PixelExternalLink as ExternalLink,
  PixelFileDiff as FileDiff,
  PixelFolder as Folder,
  PixelCamera as Camera,
  PixelGitFork as GitFork,
  PixelMonitor as Monitor,
  PixelMoon as Moon,
  PixelMore as More,
  PixelPlay as Play,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelSend as Send,
  PixelTerminal as Terminal,
  PixelTrash as Trash2,
} from "./PixelIcons";
import { copyText } from "../lib/clipboard";
import { boxStateDot, count, keptAwake, shortDate, threadStateDot } from "../lib/states";
import { api, type APIToken, type Box, type BoxPort, type PortShare, type Thread, errText } from "../lib/api";
import { useGitHubLogins, useProfileAgents, useProfiles } from "../lib/hooks";
import { ActionButton, IconButton } from "./Buttons";
import { DesktopButton } from "./DesktopButton";
import { DesktopPicture } from "./DesktopPicture";
import { LineCounts } from "./LineCounts";
import { ActionItem, ActionMenu } from "./Menus";
import { NetworkCard } from "./NetworkCard";
import { PageTabs, TabSection } from "./PageTabs";
import { PixelSelect } from "./PixelSelect";
import { AccountSelect } from "./RepoPicker";
import { FoldingCard, SettingRow, SettingRowsSkeleton, SkeletonCard } from "./Sections";
import { PortShareForm, ShareList } from "./PortShares";
import { LineSpinner, SkeletonField, SkeletonLine, SkeletonList, SkeletonText, Spinner } from "./Loading";
import { useEnvironments } from "../lib/environmentNames";
import { olderConfig } from "../lib/environments";

interface BoxDetailPageProps {
  box: Box;
  /** The tab in the address, if any. */
  tab?: string | undefined;
  onTab: (tab: string) => void;
  previewListen?: string | undefined;
  /** False for a key that may only read boxes. */
  canWrite: boolean;
  onBack: () => void;
  onOpenConsole: (opts?: { thread?: number | undefined; shell?: boolean | undefined }) => void;
  onOpenPrompt: () => void;
  onOpenGit: () => void;
  onOpenFork: () => void;
  onOpenSaveSnapshot: () => void;
  onOpenDelete: () => void;
  onOpenCreateKey: () => void;
  onOpenFiles: () => void;
  onOpenExec: () => void;
  onOpenResize: () => void;
  onOpenAddDesktop: () => void;
  onOpenMove: () => void;
  onWake: () => Promise<void>;
  onSleep: () => Promise<void>;
  onNewThread: (agent?: string) => Promise<Thread | null>;
  onNotify: (msg: string) => void;
  onRefresh: () => void;
  onOpenEnvironment: (id: string) => void;
  keyRefreshSeq: number;
}

const awakeTimes = [
  ["1h", "For 1 hour"],
  ["4h", "For 4 hours"],
  ["8h", "For 8 hours"],
  ["1d", "For 1 day"],
  ["on", "Until I turn it off"],
] as const;

const TABS = [
  ["overview", "Overview"],
  ["network", "Network"],
  ["settings", "Settings"],
] as const;

const deletionTimes = [
  ["1h", "In 1 hour"],
  ["8h", "In 8 hours"],
  ["1d", "In 1 day"],
  ["3d", "In 3 days"],
  ["7d", "In 7 days"],
  ["30d", "In 30 days"],
] as const;

export function BoxDetailPage({
  box,
  tab,
  onTab,
  previewListen,
  canWrite,
  onBack,
  onOpenConsole,
  onOpenPrompt,
  onOpenGit,
  onOpenFork,
  onOpenSaveSnapshot,
  onOpenDelete,
  onOpenCreateKey,
  onOpenFiles,
  onOpenExec,
  onOpenResize,
  onOpenAddDesktop,
  onOpenMove,
  onWake,
  onSleep,
  onNewThread,
  onNotify,
  onRefresh,
  onOpenEnvironment,
  keyRefreshSeq,
}: BoxDetailPageProps) {
  const environment = useEnvironments().get(box.environment ?? "");
  // What its credential profile is signed in to.
  const availableAgents = useProfileAgents(box.profile) ?? [];
  const [agentNames, setAgentNames] = useState<Record<string, string>>({});
  useEffect(() => {
    let live = true;
    api.listAgents(box.profile).then(list => { if (live) setAgentNames(Object.fromEntries(list.map(a => [a.name, a.display_name || a.name]))); }).catch(() => {});
    return () => { live = false; };
  }, [box.profile]);
  const profiles = useProfiles() ?? [];
  const accounts = useGitHubLogins();
  // The threads whose agents hold the login of the profile the box left.
  const [toRestart, setToRestart] = useState<Thread[]>([]);
  // null while they load, as the keys and the console output are.
  const [ports, setPorts] = useState<BoxPort[] | null>(null);
  const [boxKeys, setBoxKeys] = useState<APIToken[] | null>(null);
  const [shares, setShares] = useState<PortShare[]>([]);
  const [sharing, setSharing] = useState<number | null>(null);
  const [cachedConsole, setCachedConsole] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const isRunning = box.state === "running";
  // What the server refuses while the box is created: everything but delete
  // until it's set up, then what would change it until on-create.sh has ended.
  const settingUp = box.creating === "setup";
  const creating = !!box.creating;
  // A blank sandbox has no repository, unless one was made in it or added.
  const blank = !!environment && !environment.repos.length;
  const [madeRepo, setMadeRepo] = useState(false);
  useEffect(() => {
    if (!blank || !isRunning) return;
    let live = true;
    api.gitStatus(box.id).then(
      (s) => live && setMadeRepo(s.repos === undefined || s.repos.length > 0),
      () => live && setMadeRepo(false),
    );
    return () => {
      live = false;
    };
  }, [blank, isRunning, box.id]);
  const hasGit = !blank || madeRepo || !!box.branch;

  const loadMeta = useCallback(async () => {
    const [stRes, keysRes, sharesRes] = await Promise.all([
      api.statusBox(box.id).catch(() => null),
      api.listTokens(box.id).catch(() => []),
      api.listShares(box.id).catch(() => []),
    ]);
    setPorts((now) => (stRes ? (stRes.ports ?? []) : (now ?? [])));
    setBoxKeys(keysRes);
    setShares(sharesRes);
    if (!isRunning) {
      api
        .consoleBox(box.id)
        .then((res) => setCachedConsole(res.console))
        .catch(() => setCachedConsole(""));
    }
  }, [box.id, isRunning]);

  useEffect(() => {
    void loadMeta();
    if (!isRunning) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "visible") {
        api
          .statusBox(box.id)
          .then((st) => setPorts(st.ports ?? []))
          .catch(() => {});
      }
    }, 5000);
    return () => clearInterval(timer);
  }, [box.id, isRunning, loadMeta, keyRefreshSeq]);

  const sshCommand = `ssh ${box.id}.hutch`;
  const copyCommand = async (command: string) => {
    try {
      await copyText(command);
      onNotify(`Copied ${command}`);
    } catch (err) {
      onNotify(errText(err, "Failed to copy command"));
    }
  };

  const handleOpenPreview = async (port: number) => {
    try {
      const link = await api.portPreviewLink(box.id, port);
      // Keeps the Referer: without a preview listener, hutchd needs it over plain http.
      window.open(link.url, "_blank", "noopener");
      if (link.note) onNotify(link.note);
    } catch (err) {
      onNotify(errText(err, "Failed to open port preview"));
    }
  };

  const handleRevokeKey = async (tok: APIToken) => {
    try {
      await api.deleteToken(tok.id);
      setBoxKeys((prev) => prev && prev.filter((k) => k.id !== tok.id));
      onNotify(`Revoked key ${tok.name}`);
    } catch (err) {
      onNotify(errText(err, "Failed to revoke key"));
    }
  };

  const runAction = async (tag: string, fn: () => Promise<void>) => {
    setBusy(tag);
    try {
      await fn();
    } finally {
      setBusy(null);
    }
  };

  const changeProfile = (next: string) =>
    runAction("profile", async () => {
      try {
        const res = await api.setBoxProfile(box.id, next);
        setToRestart(res.restart);
        onNotify(`${box.id} takes the profile ${next}${res.asleep ? ", and its logins when it wakes" : ""}`);
      } catch (err) {
        onNotify(errText(err, "Failed to change the profile"));
      }
      onRefresh();
    });

  const changeAccount = (github: string) =>
    runAction("github", async () => {
      try {
        const res = await api.patchBox(box.id, { github: github || "none" });
        onNotify(`${box.id} ${res.github ? `uses the GitHub account ${res.github}` : "has no GitHub account"}${isRunning ? "" : " when it wakes"}`);
      } catch (err) {
        onNotify(errText(err, "Failed to change the GitHub account"));
      }
      onRefresh();
    });

  const changeTTL = (ttl: string) =>
    runAction("ttl", async () => {
      try {
        const res = await api.patchBox(box.id, { ttl });
        onNotify(res.expires ? `${box.id} is deleted ${shortDate(res.expires)}` : `${box.id} stays until you delete it`);
      } catch (err) {
        onNotify(errText(err, "Failed to change the deletion time"));
      }
      onRefresh();
    });

  const changeAwake = (keep_awake: string) =>
    runAction("awake", async () => {
      try {
        const res = await api.patchBox(box.id, { keep_awake });
        onNotify(res.keep_awake ? `${box.id} is ${keptAwake(res.keep_awake)}` : `${box.id} sleeps when idle`);
      } catch (err) {
        onNotify(errText(err, "Failed to change keep awake"));
      }
      onRefresh();
    });

  const restartThread = (th: Thread) =>
    runAction(`restart-${th.n}`, async () => {
      try {
        const res = await api.restartThread(box.id, th.n);
        setToRestart((cur) => cur.filter((t) => t.n !== th.n));
        onRefresh();
        onOpenConsole({ thread: res.n, shell: false });
      } catch (err) {
        onNotify(errText(err, "Failed to restart the agent"));
      }
    });

  const threads = box.threads ?? [];
  const newThread = async (agent?: string) => {
    const th = await onNewThread(agent);
    if (th) onOpenConsole({ thread: th.n, shell: false });
  };
  const stateNote = settingUp
    ? "Hutch is setting it up. Only delete works until then."
    : creating
      ? "on-create.sh is running. Terminals, commands, files and ports work; the rest waits until it ends."
      : null;

  const details = (
    [
      ["ID", box.uid],
      ["Created", box.created && shortDate(box.created)],
      ["Image", box.image || "base"],
      ["Last save", box.generation ? `${box.generation}${box.uploaded ? ", in the bucket" : ""}` : "none"],
      ["GitHub account", box.github],
      ["CPU class", box.class],
    ] as const
  ).filter(([, value]) => value);

  return (
    <div className="w-full space-y-6">
      <div>
        <button type="button" onClick={onBack} className="mb-3 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink">
          <ArrowLeft className="h-4 w-4" />
          Boxes
        </button>
        <div className="flex flex-wrap items-center justify-between gap-4">
          <div className="flex flex-wrap items-center gap-2.5">
            <h1 className="font-mono text-ui-title leading-none font-medium tracking-[-0.01em] break-all text-ink">{box.id}</h1>
            {box.environment && (
              <span className="rounded-[2px] border border-line-2 px-2.5 py-0.5 font-mono text-ui-meta text-ink-2">
                {environment?.slug ?? box.environment}
              </span>
            )}
            {olderConfig(box, environment) && (
              <span
                title="Its environment has newer configuration; apply it from the environment page"
                className="rounded-[2px] border border-warn px-2.5 py-0.5 font-mono text-ui-meta text-warn"
              >
                older config
              </span>
            )}
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <ActionMenu
              trigger={
                <>
                  <Plug className="h-5 w-5 text-ink-2" />
                  Connect
                  <ChevronDown className="h-5 w-5 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
                </>
              }
            >
              {editors.map((e) => (
                <ActionItem key={e.name} icon={<ExternalLink />} label={`Open in ${e.name}`} href={e.url(`${box.id}.hutch`)} />
              ))}
              <Separator className="my-1.5 h-px bg-line-2" />
              <ActionItem icon={<Copy />} label="Copy SSH command" hint={sshCommand} onAction={() => void copyCommand(sshCommand)} />
              <ActionItem
                icon={<Copy />}
                label="Copy SSH setup command"
                hint="hutch ssh-config, once on your computer"
                onAction={() => void copyCommand("hutch ssh-config")}
              />
              <ActionItem
                icon={<Copy />}
                label="Copy hutch local command"
                hint="Brings its work to your checkout, then it sleeps"
                disabled={creating}
                onAction={() => void copyCommand(`hutch local ${box.id}`)}
              />
            </ActionMenu>
            <ActionMenu label="More actions" trigger={<More className="h-5 w-5 text-ink-2" />}>
              <ActionItem icon={<Terminal />} label="Run command" disabled={settingUp} onAction={onOpenExec} />
              <ActionItem icon={<GitFork />} label="Fork" disabled={creating} onAction={onOpenFork} />
              {!box.kind && <ActionItem icon={<Camera />} label="Save snapshot" disabled={creating} onAction={onOpenSaveSnapshot} />}
              {!box.kind && !box.desktop && <ActionItem icon={<Monitor />} label="Add a desktop" disabled={creating} onAction={onOpenAddDesktop} />}
              <Separator className="my-1.5 h-px bg-line-2" />
              <ActionItem icon={<Trash2 />} label="Delete permanently..." danger onAction={onOpenDelete} />
            </ActionMenu>
            {box.desktop && <DesktopButton box={box} onNotify={onNotify} />}
            <button
              type="button"
              disabled={settingUp}
              onClick={() => onOpenConsole()}
              className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4 leading-none disabled:opacity-40"
            >
              <Terminal className="h-5 w-5 shrink-0" />
              Console
            </button>
          </div>
        </div>
      </div>

      {!!box.warnings?.length && (
        <div role="status" className="rounded-[2px] border border-warn px-4 py-3">
          <div className="text-ui-body text-ink">This box has problems</div>
          <ul className="mt-1 space-y-1 font-mono text-ui-meta break-words text-ink-2">
            {box.warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        </div>
      )}

      <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3 pr-2.5 pl-5">
          <div className="min-w-0">
            <h2 className="flex items-center gap-2.5 text-ui-section font-medium text-ink">
              <span className={`h-2 w-2 shrink-0 rounded-full ${creating ? "bg-warn-dot animate-working" : boxStateDot(box.state)}`} />
              <span className="capitalize">{creating ? "creating" : box.state}</span>
            </h2>
            <div className="mt-1 font-mono text-ui-meta text-ink-3">
              {box.vcpus} vCPU, {(box.mem_mib / 1024).toFixed(0)} GB · {box.machine || box.worker || "local"}
              {box.expires && (
                <>
                  {" · "}
                  <Button onPress={() => onTab("settings")} className="cursor-pointer underline underline-offset-2 hover:text-ink">
                    deleted {shortDate(box.expires)}
                  </Button>
                </>
              )}
              {box.keep_awake && (
                <>
                  {" · "}
                  <Button onPress={() => onTab("settings")} className="cursor-pointer underline underline-offset-2 hover:text-ink">
                    {keptAwake(box.keep_awake)}
                  </Button>
                </>
              )}
            </div>
            {box.asleep_why && <p className="mt-1 text-ui-meta text-warn">{box.asleep_why}</p>}
            {stateNote && <p className="mt-1 text-ui-meta text-ink-2">{stateNote}</p>}
          </div>
          {!creating && (
            <div className="flex items-center max-sm:-ml-3">
              {isRunning ? (
                <ActionButton icon={busy === "sleep" ? <LineSpinner /> : <Moon />} disabled={busy !== null} onClick={() => void runAction("sleep", onSleep)}>
                  {busy === "sleep" ? "Sleeping..." : "Sleep"}
                </ActionButton>
              ) : (
                <ActionButton icon={busy === "wake" ? <LineSpinner /> : <Play />} disabled={busy !== null} onClick={() => void runAction("wake", onWake)}>
                  {busy === "wake" ? "Waking..." : "Wake"}
                </ActionButton>
              )}
            </div>
          )}
        </div>
        <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 py-3 pr-2.5 pl-5">
          <div className="min-w-0 font-mono text-ui-meta text-ink-3">
            {hasGit ? (
              <>
                <span className="break-all text-ink-2">{box.branch || "no branch"}</span>
                {!!box.changes && ` · ${count(box.changes, "file")} changed`}
                <LineCounts added={box.added} removed={box.removed} />
                {!!box.unpushed && ` · ${count(box.unpushed, "commit")} not pushed`}
              </>
            ) : (
              "No repository"
            )}
          </div>
          <div className="flex flex-wrap items-center max-sm:-ml-3">
            <ActionButton icon={<Send />} disabled={settingUp} onClick={onOpenPrompt}>
              Prompt
            </ActionButton>
            <ActionButton icon={<FileDiff />} disabled={settingUp} onClick={onOpenGit}>
              Git
            </ActionButton>
            <ActionButton icon={<Folder />} disabled={settingUp} onClick={onOpenFiles}>
              Files
            </ActionButton>
          </div>
        </div>
      </div>

      {toRestart.length > 0 && (
        <div className="rounded-[2px] border border-line-2 bg-surface px-5 py-3">
          <p className="text-ui-body text-ink-2">
            These agents keep the login they started with, which no longer works, until they&apos;re restarted. Each one
            opens its conversation picker in a new terminal{isRunning ? "" : ", waking the box"}.
          </p>
          {toRestart.map((th) => (
            <div key={th.n} className="mt-2 flex items-center justify-between gap-3">
              <span className="min-w-0 truncate text-ui-body text-ink">
                <span className="font-mono text-ink-3">#{th.n}</span> {th.agent} · {th.title}
              </span>
              <button
                type="button"
                disabled={busy !== null || settingUp}
                onClick={() => void restartThread(th)}
                className="inline-flex ui-button-secondary shrink-0 items-center px-4 disabled:opacity-45"
              >
                {busy === `restart-${th.n}` ? "Restarting..." : "Restart"}
              </button>
            </div>
          ))}
        </div>
      )}

      <PageTabs label="Box sections" tabs={TABS} active={TABS.find(([id]) => id === tab)?.[0] ?? "overview"} onChange={onTab}>
        <TabSection id="overview">
          <div className="rounded-[2px] bg-surface">
            <div className="ui-card-header pr-2.5">
              <h2 className="text-ui-section font-medium text-ink">Threads</h2>
              <ActionMenu
                disabled={settingUp}
                trigger={
                  <>
                    <Plus className="h-5 w-5 text-ink-2" />
                    New thread
                    <ChevronDown className="h-5 w-5 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
                  </>
                }
              >
                {availableAgents.map((ag) => (
                  <ActionItem key={ag} icon={<AgentIcon agent={ag} />} label={agentNames[ag] || ag} onAction={() => void newThread(ag)} />
                ))}
                {availableAgents.length > 0 && <Separator className="my-1.5 h-px bg-line-2" />}
                <ActionItem icon={<Terminal />} label="Shell" onAction={() => void newThread()} />
              </ActionMenu>
            </div>
            <div className="divide-y-2 divide-bg">
              {threads.length === 0 ? (
                <div className="px-5 py-4 text-ui-body text-ink-3">No threads yet.</div>
              ) : (
                threads.map((th) => (
                  <button
                    key={th.n}
                    type="button"
                    onClick={() => onOpenConsole({ thread: th.n, shell: false })}
                    className="flex min-h-15 w-full items-center justify-between gap-3 px-5 py-3 text-left hover:bg-surface-2"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      <span className="font-mono text-ui-meta text-ink-3">#{th.n}</span>
                      {th.agent ? (
                        <AgentIcon agent={th.agent} className="h-6 w-6 text-ink-2" />
                      ) : (
                        <Terminal className="h-6 w-6 text-ink-3" />
                      )}
                      <div className="min-w-0">
                        <div className="truncate text-ui-body font-medium text-ink">
                          {th.title || th.agent || "shell"}
                        </div>
                        {th.agent && <div className="font-mono text-ui-meta text-ink-3">{th.agent}</div>}
                      </div>
                    </div>
                    <div className="flex shrink-0 items-center gap-3">
                      <span className="inline-flex items-center gap-1.5 font-mono text-ui-meta text-ink-2">
                        {th.state === "working" || th.state === "verifying" ? (
                          <Spinner className={th.state === "verifying" ? "text-warn-dot" : "text-accent"} />
                        ) : (
                          <span className={`h-1.5 w-1.5 rounded-full ${threadStateDot(th.state)}`} />
                        )}
                        {th.state || "idle"}
                      </span>
                      {th.unread && (
                        <span className="rounded-[2px] border border-accent-line bg-accent-bg px-1.5 py-0.5 font-mono text-ui-caption text-accent-ink">
                          unread
                        </span>
                      )}
                      <span className="inline-flex items-center gap-1 text-ui-meta font-medium text-ink">
                        Attach
                        <ChevronRight className="h-5 w-5 text-ink-3" />
                      </span>
                    </div>
                  </button>
                ))
              )}
            </div>
          </div>

          {box.desktop && !settingUp && <DesktopPicture box={box} canOpen={canWrite && box.inbound !== "locked"} onNotify={onNotify} />}

          <div className="rounded-[2px] bg-surface">
            <div className="ui-card-header">
              <h2 className="text-ui-section font-medium text-ink">Listening ports</h2>
            </div>
            <div className="divide-y-2 divide-bg">
              {isRunning && !ports ? (
                <SkeletonText lines={1} label="Loading ports" className="px-5 py-4" />
              ) : !ports?.length ? (
                <div className="px-5 py-4 text-ui-body text-ink-3">
                  {isRunning ? "Nothing is listening." : "Wake the box to see its ports."}
                </div>
              ) : (
                ports.map((p) => (
                  <div key={p.port}>
                    <div className="flex flex-wrap items-center justify-between gap-x-4 py-1.5 pr-2.5 pl-5">
                      <div className="font-mono text-ui-meta text-ink-3">
                        <span className="mr-2.5 text-ui-body font-medium text-ink">:{p.port}</span>
                        {p.loopback ? "127.0.0.1" : "0.0.0.0"}
                      </div>
                      <div className="flex items-center max-sm:-ml-3">
                        <ActionButton icon={<ExternalLink />} disabled={box.inbound === "locked"} onClick={() => void handleOpenPreview(p.port)}>
                          Preview
                        </ActionButton>
                        <ActionButton
                          icon={<Send />}
                          disabled={box.inbound === "locked" || !previewListen}
                          onClick={() => setSharing(sharing === p.port ? null : p.port)}
                        >
                          Share
                        </ActionButton>
                        <IconButton
                          icon={<Copy />}
                          label={`Copy forward command for port ${p.port}`}
                          onClick={() => void copyCommand(`hutch forward ${box.id} ${p.port}`)}
                        />
                      </div>
                    </div>
                    {sharing === p.port && (
                      <PortShareForm
                        boxId={box.id}
                        port={p.port}
                        onCreated={(sh) => setShares((prev) => [...prev, sh])}
                        onClose={() => setSharing(null)}
                        onNotify={onNotify}
                      />
                    )}
                  </div>
                ))
              )}
            </div>
            <ShareList
              boxId={box.id}
              shares={shares}
              onRevoked={(id) => setShares((prev) => prev.filter((sh) => sh.id !== id))}
              onNotify={onNotify}
            />
            {!!ports?.length && (box.inbound === "locked" || !previewListen) && (
              <div className="border-t-2 border-bg px-5 py-2.5 text-ui-meta text-ink-3">
                {box.inbound === "locked"
                  ? "Previews and share links are off while inbound is locked, in the Network tab."
                  : "To share ports, set api.preview_listen in hutch.toml."}
              </div>
            )}
          </div>

          {!isRunning && !creating && (
            <FoldingCard id="last-console" title="Last console output">
              {cachedConsole === null ? (
                <SkeletonText lines={4} className="p-5" />
              ) : (
                <pre className="max-h-60 overflow-auto p-5 font-mono text-ui-meta leading-5 text-ink-2">{cachedConsole || "None was kept."}</pre>
              )}
            </FoldingCard>
          )}
        </TabSection>
        <TabSection id="network">
          <NetworkCard box={box} onNotify={onNotify} onUpdated={onRefresh} />
        </TabSection>
        <TabSection id="settings">
          <div className="rounded-[2px] bg-surface">
            <div className="ui-card-header">
              <h2 className="text-ui-section font-medium text-ink">Settings</h2>
            </div>
            <div className="divide-y-2 divide-bg">
              {box.profile && box.kind !== "template" && profiles.length > 1 && (
                <SettingRow title="Credential profile" help="Its agents use this profile's logins.">
                  <PixelSelect
                    ariaLabel="Credential profile"
                    value={box.profile}
                    onChange={(v) => {
                      if (busy === null && v !== box.profile) void changeProfile(v);
                    }}
                    options={profiles.map((p) => ({ value: p.name, label: p.name }))}
                    className="max-w-[280px]"
                  />
                </SettingRow>
              )}
              {box.environment && !environment?.isolated && (
                <SettingRow title="GitHub account" help="Its environment's, for all of its boxes.">
                  <div className="flex items-center gap-3">
                    <span className="font-mono text-ui-body text-ink">{box.github || "None"}</span>
                    <button type="button" onClick={() => onOpenEnvironment(box.environment ?? "")} className="ui-button-secondary px-4">
                      Change for {environment?.slug ?? "its environment"}
                    </button>
                  </div>
                </SettingRow>
              )}
              {!box.environment && !box.kind && box.profile && accounts.length > 0 && (
                <SettingRow title="GitHub account" help="It clones, pushes and commits as this account.">
                  <AccountSelect
                    accounts={accounts}
                    none
                    value={box.github ?? ""}
                    onChange={(next) => {
                      if (busy === null && !creating && next !== (box.github ?? "")) void changeAccount(next);
                    }}
                    className="max-w-[280px]"
                  />
                </SettingRow>
              )}
              <SettingRow title="Size" help={`${box.vcpus} vCPU, ${(box.mem_mib / 1024).toFixed(0)} GB of memory`}>
                <button type="button" disabled={creating} onClick={onOpenResize} className="ui-button-secondary px-4 disabled:opacity-45">
                  Resize...
                </button>
              </SettingRow>
              <SettingRow title="Machine" help={`Runs on ${box.machine || box.worker || "local"}`}>
                <button type="button" disabled={creating} onClick={onOpenMove} className="ui-button-secondary px-4 disabled:opacity-45">
                  Move...
                </button>
              </SettingRow>
              {!box.kind && (
                <SettingRow
                  title="Keep awake"
                  help={`${box.keep_awake ? `It's ${keptAwake(box.keep_awake)}.` : "It sleeps when idle."} A box kept awake holds its memory.`}
                >
                  <div className="flex w-full max-w-[280px] items-center gap-2">
                    <PixelSelect
                      ariaLabel="Keep the box awake"
                      value=""
                      onChange={(v) => {
                        if (busy === null) void changeAwake(v);
                      }}
                      options={[
                        { value: "", label: "Keep awake...", disabled: true },
                        ...awakeTimes.map(([value, label]) => ({ value, label, disabled: creating })),
                      ]}
                      mono={false}
                    />
                    {box.keep_awake && (
                      <button type="button" disabled={creating || busy !== null} onClick={() => void changeAwake("")} className="ui-button-secondary shrink-0 px-4 disabled:opacity-45">
                        Turn off
                      </button>
                    )}
                  </div>
                </SettingRow>
              )}
              {!box.kind && (
                <SettingRow
                  title="Deletion"
                  help={box.expires ? `Deleted ${shortDate(box.expires)}, with its backups and any work not pushed.` : "It stays until you delete it."}
                >
                  <div className="flex w-full max-w-[280px] items-center gap-2">
                    <PixelSelect
                      ariaLabel="Delete the box"
                      value=""
                      onChange={(v) => {
                        if (busy === null) void changeTTL(v);
                      }}
                      options={[
                        { value: "", label: "Set a time...", disabled: true },
                        ...deletionTimes.map(([value, label]) => ({ value, label, disabled: creating })),
                      ]}
                      mono={false}
                    />
                    {box.expires && (
                      <button type="button" disabled={creating || busy !== null} onClick={() => void changeTTL("")} className="ui-button-secondary shrink-0 px-4 disabled:opacity-45">
                        Keep it
                      </button>
                    )}
                  </div>
                </SettingRow>
              )}
            </div>
          </div>

          <div className="rounded-[2px] bg-surface">
            <div className="ui-card-header pr-2.5">
              <h2 className="text-ui-section font-medium text-ink">API keys for this box</h2>
              <ActionButton icon={<Plus />} onClick={onOpenCreateKey}>
                Create
              </ActionButton>
            </div>
            <div className="divide-y-2 divide-bg">
              {!boxKeys ? (
                <SkeletonText lines={1} label="Loading API keys" className="px-5 py-5" />
              ) : boxKeys.length === 0 ? (
                <div className="px-5 py-5 text-ui-body text-ink-3">
                  No keys scoped exclusively to <span className="font-mono">{box.id}</span>.
                </div>
              ) : (
                boxKeys.map((tok) => (
                  <div key={tok.id} className="flex items-center justify-between gap-2 px-5 py-3">
                    <div className="min-w-0">
                      <div className="truncate font-mono text-ui-body font-medium text-ink">{tok.name}</div>
                      <div className="mt-0.5 flex flex-wrap gap-1">
                        {tok.scopes.map((sc) => (
                          <span
                            key={sc}
                            className="rounded-[2px] border border-line-2 px-1.5 py-0.2 font-mono text-ui-caption text-ink-2"
                          >
                            {sc}
                          </span>
                        ))}
                      </div>
                    </div>
                    <button
                      type="button"
                      onClick={() => void handleRevokeKey(tok)}
                      className="ui-button border border-line-2 px-4 text-err hover:border-err-line hover:bg-err-bg"
                    >
                      Revoke
                    </button>
                  </div>
                ))
              )}
            </div>
          </div>

          <FoldingCard id="box-details" title="Details" startOpen>
            <dl className="grid gap-x-4 gap-y-5 p-5 sm:grid-cols-2 lg:grid-cols-3">
              {details.map(([label, value]) => (
                <div key={label} className="min-w-0">
                  <dt className="text-ui-meta text-ink-3">{label}</dt>
                  <dd className="mt-1 font-mono text-ui-body break-all text-ink">{value}</dd>
                </div>
              ))}
            </dl>
          </FoldingCard>
        </TabSection>
      </PageTabs>
    </div>
  );
}

/** The box's page until its box is here. */
export function BoxSkeleton({ id, tab, onTab, onBack }: { id: string; tab: string | undefined; onTab: (tab: string) => void; onBack: () => void }) {
  const active = TABS.find(([t]) => t === tab)?.[0] ?? "overview";
  return (
    <div role="status" aria-label="Loading box" className="w-full space-y-6">
      <div>
        <button type="button" onClick={onBack} className="mb-3 inline-flex items-center gap-1.5 text-ui-body text-ink-2 hover:text-ink">
          <ArrowLeft className="h-4 w-4" />
          Boxes
        </button>
        <div className="flex flex-wrap items-center justify-between gap-4">
          <h1 className="font-mono text-ui-title leading-none font-medium tracking-[-0.01em] break-all text-ink">{id}</h1>
          <SkeletonField width="110px" />
        </div>
      </div>
      <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
        <div className="space-y-2.5 px-5 py-4">
          <SkeletonLine width="88px" className="h-[14px]" />
          <SkeletonLine width="180px" className="opacity-60" />
        </div>
        <div className="flex h-17 items-center px-5">
          <SkeletonLine width="220px" className="opacity-60" />
        </div>
      </div>
      <PageTabs label="Box sections" tabs={TABS} active={active} onChange={onTab} />
      {active === "overview" ? (
        <>
          <SkeletonCard title="Threads">
            <SkeletonList rows={2} rowClassName="flex min-h-15 flex-col justify-center px-5" />
          </SkeletonCard>
          <SkeletonCard title="Listening ports">
            <SkeletonText lines={1} className="px-5 py-4" />
          </SkeletonCard>
        </>
      ) : (
        <SkeletonCard title={active === "network" ? "Network" : "Settings"}>
          <SettingRowsSkeleton rows={2} />
        </SkeletonCard>
      )}
    </div>
  );
}

// Remote editors open /workspace over SSH through the box's <box>.hutch entry,
// which hutch ssh-config adds on the computer the editor runs on.
const editors = [
  { name: "VS Code", url: (h: string) => `vscode://vscode-remote/ssh-remote+${h}/workspace` },
  { name: "Cursor", url: (h: string) => `cursor://vscode-remote/ssh-remote+${h}/workspace` },
  { name: "Zed", url: (h: string) => `zed://ssh/${h}/workspace` },
];
