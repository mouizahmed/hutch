import { useCallback, useEffect, useRef, useState } from "react";
import {
  AgentIcon,
  PixelArrowLeft as ArrowLeft,
  PixelCamera as Camera,
  PixelCheck as Check,
  PixelChevronRight as ChevronRight,
  PixelCopy as Copy,
  PixelExternalLink as ExternalLink,
  PixelFileDiff as FileDiff,
  PixelFolder as Folder,
  PixelGitFork as GitFork,
  PixelKey as KeyRound,
  PixelMoon as Moon,
  PixelPlay as Play,
  PixelPlug as Plug,
  PixelPlus as Plus,
  PixelSend as Send,
  PixelServer as Server,
  PixelSliders as Sliders,
  PixelTerminal as Terminal,
  PixelTrash as Trash2,
} from "./PixelIcons";
import { copyText } from "../lib/clipboard";
import { boxStateDot, threadStateDot } from "../lib/states";
import { api, type APIToken, type Box, type BoxPort, type PortShare, type Thread, errText } from "../lib/api";
import { useProfileAgents, useProfiles } from "../lib/hooks";
import { NetworkCard } from "./NetworkCard";
import { PixelSelect } from "./PixelSelect";
import { PortShareForm, ShareList } from "./PortShares";
import { ThreadReply } from "./BoxOps";
import { LineSpinner, Spinner } from "./Loading";
import { useEnvironments } from "../lib/environmentNames";
import { olderConfig } from "../lib/environments";

interface BoxDetailPageProps {
  box: Box;
  previewListen?: string | undefined;
  onBack: () => void;
  onOpenConsole: (opts?: { thread?: number | undefined; shell?: boolean | undefined }) => void;
  onOpenPrompt: () => void;
  onOpenGit: () => void;
  onOpenFork: () => void;
  onOpenDelete: () => void;
  onOpenCreateKey: () => void;
  onOpenFiles: () => void;
  onOpenExec: () => void;
  onOpenResize: () => void;
  onOpenMove: () => void;
  onWake: () => Promise<void>;
  onSleep: () => Promise<void>;
  onSnapshot: () => Promise<void>;
  onNewThread: (agent?: string) => Promise<Thread | null>;
  onNotify: (msg: string) => void;
  onRefresh: () => void;
  keyRefreshSeq: number;
}

export function BoxDetailPage({
  box,
  previewListen,
  onBack,
  onOpenConsole,
  onOpenPrompt,
  onOpenGit,
  onOpenFork,
  onOpenDelete,
  onOpenCreateKey,
  onOpenFiles,
  onOpenExec,
  onOpenResize,
  onOpenMove,
  onWake,
  onSleep,
  onSnapshot,
  onNewThread,
  onNotify,
  onRefresh,
  keyRefreshSeq,
}: BoxDetailPageProps) {
  const environment = useEnvironments().get(box.environment ?? "");
  // What its credential profile is signed in to.
  const availableAgents = useProfileAgents(box.profile);
  const [agentNames, setAgentNames] = useState<Record<string, string>>({});
  useEffect(() => {
    let live = true;
    api.listAgents(box.profile).then(list => { if (live) setAgentNames(Object.fromEntries(list.map(a => [a.name, a.display_name || a.name]))); }).catch(() => {});
    return () => { live = false; };
  }, [box.profile]);
  const profiles = useProfiles();
  // The threads whose agents hold the login of the profile the box left.
  const [toRestart, setToRestart] = useState<Thread[]>([]);
  const [ports, setPorts] = useState<BoxPort[]>([]);
  const [boxKeys, setBoxKeys] = useState<APIToken[]>([]);
  const [shares, setShares] = useState<PortShare[]>([]);
  const [sharing, setSharing] = useState<number | null>(null);
  const [cachedConsole, setCachedConsole] = useState("");
  const [copiedSsh, setCopiedSsh] = useState(false);
  const [busy, setBusy] = useState<string | null>(null);
  const [replyTo, setReplyTo] = useState<number | null>(null);
  const isRunning = box.state === "running";
  // What the server refuses while the box is created: everything but delete
  // until it's set up, then what would change it until on-create.sh has ended.
  const settingUp = box.creating === "setup";
  const creating = !!box.creating;
  // A blank sandbox has no Git page, unless /workspace was made a repository.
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
    if (stRes) setPorts(stRes.ports ?? []);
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
      if (command === sshCommand) {
        setCopiedSsh(true);
        setTimeout(() => setCopiedSsh(false), 1800);
      }
    } catch (err) {
      onNotify(errText(err, "Failed to copy command"));
    }
  };

  const handleOpenPreview = async (port: number) => {
    try {
      const link = await api.portPreviewLink(box.id, port);
      window.open(link.url, "_blank", "noopener,noreferrer");
    } catch (err) {
      onNotify(errText(err, "Failed to open port preview"));
    }
  };

  const handleRevokeKey = async (tok: APIToken) => {
    try {
      await api.deleteToken(tok.id);
      setBoxKeys((prev) => prev.filter((k) => k.id !== tok.id));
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
  const unreadCount = threads.filter((t) => t.unread).length;

  return (
    <div className="w-full">
      <button
        type="button"
        onClick={onBack}
        className="mb-5 inline-flex items-center gap-2 text-ui-body text-ink-2 hover:text-ink"
      >
        <ArrowLeft className="h-4 w-4" />
        Boxes
      </button>

      {/* Title & machine ID line */}
      <div className="mb-6">
        <div className="flex flex-wrap items-center gap-3">
          <h1 className="font-mono text-ui-title font-medium tracking-[-0.01em] text-ink">{box.id}</h1>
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
          {creating && (
            <span className="rounded-[2px] border border-warn px-2.5 py-0.5 font-mono text-ui-meta text-warn">
              creating
            </span>
          )}
          {!isRunning && !creating && (
            <span className="rounded-[2px] border border-line-2 bg-sleep-bg px-2.5 py-0.5 font-mono text-ui-meta text-sleep">
              {box.state}
            </span>
          )}
        </div>
        <div className="mt-2 flex flex-wrap items-center gap-5 font-mono text-ui-body text-ink-2">
          {box.uid && <span>{box.uid}</span>}
          {box.branch && <span>{box.branch}</span>}
          {box.class && <span className="text-ink-3">{box.class}</span>}
        </div>
      </div>

      {!!box.warnings?.length && (
        <div role="status" className="mb-6 rounded-[2px] border border-warn px-4 py-3">
          <div className="text-ui-body text-ink">This box was set up with problems</div>
          <ul className="mt-1 space-y-1 font-mono text-ui-meta break-words text-ink-2">
            {box.warnings.map((w) => (
              <li key={w}>{w}</li>
            ))}
          </ul>
        </div>
      )}

      {/* Monochrome icon action bar (boat.dev rhythm) */}
      <div className="mb-7 flex flex-wrap items-center gap-x-4 gap-y-2">
        <ActionButton
          icon={copiedSsh ? <Check className="h-5 w-5 text-ok" /> : <Terminal className="h-5 w-5" />}
          label={copiedSsh ? "Copied SSH" : "Copy SSH"}
          onClick={() => void copyCommand(sshCommand)}
        />
        <OpenInEditor host={`${box.id}.hutch`} onCopySshConfig={() => void copyCommand("hutch ssh-config")} />
        <ActionButton
          icon={<Terminal className="h-5 w-5" />}
          label="Console"
          badge={!isRunning && !creating ? "wakes" : undefined}
          disabled={settingUp}
          onClick={() => onOpenConsole()}
        />
        <ActionButton
          icon={<Send className="h-5 w-5" />}
          label="Prompt"
          badge={!isRunning && !creating ? "wakes" : undefined}
          disabled={settingUp}
          onClick={onOpenPrompt}
        />
        {hasGit && (
          <ActionButton
            icon={<FileDiff className="h-5 w-5" />}
            label="Git"
            badge={(box.changes ?? 0) > 0 ? String(box.changes) : undefined}
            disabled={settingUp}
            onClick={onOpenGit}
          />
        )}
        <ActionButton
          icon={<Copy className="h-5 w-5" />}
          label="Copy hutch local"
          title="Bring this box's branch and agent sessions into a workstation checkout and put the box to sleep"
          disabled={creating}
          onClick={() => void copyCommand(`hutch local ${box.id}`)}
        />
        {isRunning ? (
          <ActionButton
            icon={busy === "sleep" ? <LineSpinner /> : <Moon className="h-5 w-5" />}
            label={busy === "sleep" ? "Sleeping..." : "Sleep"}
            disabled={busy !== null || creating}
            onClick={() => void runAction("sleep", onSleep)}
          />
        ) : (
          <ActionButton
            icon={busy === "wake" ? <LineSpinner /> : <Play className="h-5 w-5" />}
            label={busy === "wake" ? "Waking..." : "Wake"}
            disabled={busy !== null || creating}
            onClick={() => void runAction("wake", onWake)}
          />
        )}
        <ActionButton
          icon={<Folder className="h-5 w-5" />}
          label="Files"
          badge={!isRunning && !creating ? "asleep" : undefined}
          disabled={settingUp}
          onClick={onOpenFiles}
        />
        <ActionButton
          icon={<Terminal className="h-5 w-5" />}
          label="Run command"
          badge={!isRunning && !creating ? "wakes" : undefined}
          disabled={settingUp}
          onClick={onOpenExec}
        />
        <ActionButton icon={<GitFork className="h-5 w-5" />} label="Fork" disabled={creating} onClick={onOpenFork} />
        <ActionButton icon={<Sliders className="h-5 w-5" />} label="Resize" disabled={creating} onClick={onOpenResize} />
        <ActionButton icon={<Server className="h-5 w-5" />} label="Move" disabled={creating} onClick={onOpenMove} />

        <ActionButton
          icon={<Camera className="h-5 w-5" />}
          label={busy === "snap" ? "Snapshotting..." : "Snapshot"}
          disabled={!isRunning || creating || busy !== null}
          title={!isRunning ? "An asleep box is already its latest snapshot" : "Save checkpoint"}
          onClick={() => void runAction("snap", onSnapshot)}
        />
        <button
          type="button"
          onClick={onOpenDelete}
          className="inline-flex h-11 items-center gap-2.5 rounded-[2px] px-4 text-ui-body text-ink-2 hover:bg-err-bg hover:text-err"
        >
          <Trash2 className="h-4 w-4" />
          Delete permanently...
        </button>
      </div>

      {creating && (
        <div className="mb-5 rounded-[2px] border border-line-2 bg-surface px-4 py-3 text-ui-body text-ink">
          <span className="font-medium">Box is still being created.</span>{" "}
          <span className="text-ink-2">
            {settingUp
              ? "Hutch is setting it up. Only delete works until then."
              : "on-create.sh is running. Terminals, commands, files and ports work; the rest waits until it ends."}
          </span>
        </div>
      )}

      {/* Asleep state banner (non-waking) */}
      {!isRunning && !creating && (
        <div className="mb-5 flex flex-wrap items-center justify-between gap-3 rounded-[2px] bg-sleep-bg px-4 py-3">
          <div className="text-ui-body text-ink">
            <span className="font-medium">Box is {box.state}.</span>{" "}
            <span className="text-ink-2">
              Showing cached metadata{box.generation ? ` from snapshot gen ${box.generation}` : ""}. Reading this page does not wake the VM.
            </span>
          </div>
          <button
            type="button"
            disabled={busy !== null}
            onClick={() => void runAction("wake", onWake)}
            className="inline-flex ui-button-primary items-center gap-1.5 px-4 disabled:opacity-45"
          >
            {busy === "wake" ? <LineSpinner /> : <Play className="h-5 w-5" />}
            {busy === "wake" ? "Waking..." : "Wake box"}
          </button>
        </div>
      )}

      {/* 2-row 5-column metadata summary grid */}
      <div className="mb-5 rounded-[2px] bg-surface p-5">
        <div className="grid grid-cols-2 gap-x-4 gap-y-5 sm:grid-cols-3 lg:grid-cols-5">
          <MetaItem label="State">
            <span className="inline-flex items-center gap-1.5">
              <span className={`h-1.5 w-1.5 rounded-full ${boxStateDot(box.state)}`} />
              {box.state}
            </span>
          </MetaItem>
          <MetaItem label="Created">
            {box.created ? new Date(box.created).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" }) : "—"}
          </MetaItem>
          {box.expires && (
            <MetaItem label="Expires">
              {new Date(box.expires).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" })}
            </MetaItem>
          )}
          <MetaItem label="Type" mono>
            {box.image || "base"} · {box.vcpus} vCPU / {(box.mem_mib / 1024).toFixed(0)} GB
          </MetaItem>
          <MetaItem label="Snapshot" mono>
            {box.generation ? `gen ${box.generation}${box.uploaded ? " · bucket" : ""}` : "none"}
          </MetaItem>
          <MetaItem label="Network" mono>
            {box.egress || "open"} · {box.inbound || "proxy"}
          </MetaItem>

          <MetaItem label="Machine" mono>
            {box.machine || box.worker || "local"}
          </MetaItem>
          {box.profile && (
            <MetaItem label="Profile" mono>
              {profiles.length > 1 && box.kind !== "template" ? (
                <PixelSelect
                  ariaLabel="Credential profile"
                  value={box.profile}
                  onChange={(v) => {
                    if (busy === null && v !== box.profile) void changeProfile(v);
                  }}
                  options={profiles.map((p) => ({ value: p.name, label: p.name }))}
                />
              ) : (
                box.profile
              )}
            </MetaItem>
          )}
          {box.github && (
            <MetaItem label="GitHub" mono>
              {box.github}
            </MetaItem>
          )}
          <MetaItem label="Workspace" mono>
            {(box.added || box.removed) ? (
              <span>
                <span className="text-ok">+{box.added ?? 0}</span>{" "}
                <span className="text-err">-{box.removed ?? 0}</span> · {box.changes ?? 0} files
              </span>
            ) : (
              `${box.changes ?? 0} files · ${box.unpushed ?? 0} unpushed`
            )}
          </MetaItem>
          <MetaItem label="SSH" mono>
            <button type="button" onClick={() => void copyCommand(sshCommand)} className="truncate hover:underline">
              {sshCommand}
            </button>
          </MetaItem>
          <MetaItem label="Threads">
            {threads.length}
            {unreadCount > 0 && <span className="ml-1.5 text-accent">· {unreadCount} unread</span>}
          </MetaItem>
          <MetaItem label="Auth broker">
            <span className="inline-flex items-center gap-1.5">
              <span className="h-1.5 w-1.5 rounded-full bg-ok-dot" />
              sealed (0 guest secrets)
            </span>
          </MetaItem>
        </div>
      </div>

      {toRestart.length > 0 && (
        <div className="mb-5 rounded-[2px] border border-line-2 bg-surface px-5 py-3">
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

      {/* Threads card */}
      <div className="mb-5 rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <div className="flex items-center gap-2 text-ui-section font-medium">
            <Terminal className="h-5 w-5 text-ink-2" />
            Threads
          </div>
          <div className="flex items-center gap-1.5">
            {availableAgents.map((ag) => (
              <button
                key={ag}
                type="button"
                onClick={() => void (async () => {
                  const th = await onNewThread(ag);
                  if (th) onOpenConsole({ thread: th.n, shell: false });
                })()}
                className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5"
              >
                <AgentIcon agent={ag} className="h-4 w-4 text-ink-2" />
                {agentNames[ag] || ag}
              </button>
            ))}
            <button
              type="button"
              onClick={() => void (async () => {
                const th = await onNewThread();
                if (th) onOpenConsole({ thread: th.n, shell: false });
              })()}
              className="inline-flex ui-button-secondary items-center gap-1.5 px-3.5"
            >
              <Terminal className="h-5 w-5 text-ink-2" />
              Shell
            </button>
          </div>
        </div>
        <div className="divide-y-2 divide-bg">
          {threads.length === 0 ? (
            <div className="flex items-center justify-between px-5 py-3.5 text-ui-body text-ink-3">
              <span>No active threads yet.</span>
              <button
                type="button"
                onClick={() => void (async () => {
                  const th = await onNewThread();
                  if (th) onOpenConsole({ thread: th.n });
                })()}
                className="text-ui-meta text-ink hover:underline"
              >
                Open shell ›
              </button>
            </div>
          ) : (
            threads.map((th) => (
              <div key={th.n}>
              <div className="flex min-h-15 w-full items-center hover:bg-surface-2">
              <button
                type="button"
                onClick={() => onOpenConsole({ thread: th.n, shell: false })}
                className="flex min-w-0 flex-1 items-center justify-between gap-3 py-3 pl-5 pr-3 text-left"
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
              {th.agent && (
                <button
                  type="button"
                  onClick={() => setReplyTo((cur) => (cur === th.n ? null : th.n))}
                  aria-expanded={replyTo === th.n}
                  title={`Type a message into #${th.n} without attaching`}
                  className={`mr-3 inline-flex h-11 shrink-0 items-center gap-1.5 rounded-[2px] border px-4 text-ui-body ${
                    replyTo === th.n
                      ? "border-accent-line bg-accent-bg text-ink"
                      : "border-line-2 text-ink hover:border-line-strong"
                  }`}
                >
                  <Send className="h-4 w-4 text-ink-2" />
                  Reply
                </button>
              )}
              </div>
              {replyTo === th.n && (
                <ThreadReply box={box} thread={th} onNotify={onNotify} onDone={() => setReplyTo(null)} />
              )}
              </div>
            ))
          )}
        </div>
      </div>

      {/* Live 3-way Network Card */}
      <div className="mb-5">
        <NetworkCard box={box} onNotify={onNotify} onUpdated={onRefresh} />
      </div>

      {/* Listening ports + Box-scoped API keys side by side */}
      <div className="mb-5 grid grid-cols-1 gap-5 lg:grid-cols-2">
        <div className="flex flex-col rounded-[2px] bg-surface">
          <div className="ui-card-header">
            <div className="flex items-center gap-2 text-ui-section font-medium">
              <Plug className="h-5 w-5 text-ink-2" />
              Listening ports
            </div>
            <span className="font-mono text-ui-meta text-ink-3">
              {isRunning ? `${ports.length} open` : "asleep"}
            </span>
          </div>
          <div className="flex-1 divide-y-2 divide-bg">
            {ports.length === 0 ? (
              <div className="px-5 py-5 text-ui-body text-ink-3">
                {isRunning ? "No listening TCP ports detected." : "Wake the box to inspect listening ports."}
              </div>
            ) : (
              ports.map((p) => (
                <div key={p.port}>
                  <div className="flex items-center justify-between gap-2 px-5 py-3">
                    <div>
                      <span className="font-mono text-ui-body font-medium text-ink">:{p.port}</span>
                      <span className="ml-2 font-mono text-ui-meta text-ink-3">
                        {p.loopback ? "127.0.0.1 · loopback" : "0.0.0.0"}
                      </span>
                    </div>
                    <div className="flex flex-wrap justify-end gap-2">
                      <button
                        type="button"
                        aria-label={`Copy forward command for port ${p.port}`}
                        onClick={() => void copyCommand(`hutch forward ${box.id} ${p.port}`)}
                        className="inline-flex ui-button-secondary items-center gap-1.5 px-4"
                      >
                        <Copy className="h-4 w-4" />
                        Copy forward
                      </button>
                      <button
                        type="button"
                        disabled={box.inbound === "locked"}
                        onClick={() => void handleOpenPreview(p.port)}
                        className="inline-flex ui-button-secondary items-center gap-1.5 px-4 disabled:opacity-40"
                      >
                        <ExternalLink className="h-4 w-4" />
                        Preview
                      </button>
                      <button
                        type="button"
                        disabled={box.inbound === "locked" || !previewListen}
                        title={box.inbound === "locked" ? "Inbound is locked" : undefined}
                        aria-label={`Share port ${p.port}`}
                        onClick={() => setSharing(sharing === p.port ? null : p.port)}
                        className="inline-flex ui-button-secondary items-center gap-1.5 px-4 disabled:opacity-40"
                      >
                        <Send className="h-4 w-4" />
                        Share
                      </button>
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
          <div className="border-t border-line px-5 py-2.5 text-ui-meta text-ink-3">
            {previewListen
              ? `Previews open on isolated origin (${previewListen}) so box apps cannot call /v1 with your session.`
              : "Set api.preview_listen in hutch.toml to isolate port previews on a dedicated origin."}
          </div>
        </div>

        <div className="flex flex-col rounded-[2px] bg-surface">
          <div className="ui-card-header">
            <div className="flex items-center gap-2 text-ui-section font-medium">
              <KeyRound className="h-5 w-5 text-ink-2" />
              API keys for this box
            </div>
            <button
              type="button"
              onClick={onOpenCreateKey}
              className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5"
            >
              <Plus className="h-4 w-4" />
              Create
            </button>
          </div>
          <div className="flex-1 divide-y-2 divide-bg">
            {boxKeys.length === 0 ? (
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
      </div>

      {/* Asleep-only cached console card */}
      {!isRunning && (
        <div className="rounded-[2px] bg-surface">
          <div className="ui-card-header text-ui-section font-medium">
            <span>Last console output (cached)</span>
            <span className="font-mono text-ui-meta text-ink-3">non-waking read</span>
          </div>
          <pre className="max-h-60 overflow-auto p-4 font-mono text-ui-meta leading-5 text-ink-2">
            {cachedConsole || "No serial console log captured."}
          </pre>
        </div>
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

function OpenInEditor({ host, onCopySshConfig }: { host: string; onCopySshConfig: () => void }) {
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!open) return;
    const close = (e: MouseEvent | KeyboardEvent) => {
      if (e instanceof KeyboardEvent ? e.key === "Escape" : !ref.current?.contains(e.target as Node)) setOpen(false);
    };
    document.addEventListener("mousedown", close);
    document.addEventListener("keydown", close);
    return () => {
      document.removeEventListener("mousedown", close);
      document.removeEventListener("keydown", close);
    };
  }, [open]);
  return (
    <div ref={ref} className="relative">
      <ActionButton
        icon={<ExternalLink className="h-5 w-5" />}
        label="Open in editor"
        title={`Opens /workspace over SSH as ${host}; needs hutch ssh-config on this computer`}
        onClick={() => setOpen((v) => !v)}
      />
      {open && (
        <div
          role="menu"
          className="absolute top-full left-0 z-20 mt-1 w-56 rounded-[2px] border border-line-2 bg-surface py-1 shadow-lg"
        >
          {editors.map((e) => (
            <a
              key={e.name}
              role="menuitem"
              href={e.url(host)}
              onClick={() => setOpen(false)}
              className="block px-4 py-2.5 text-ui-body text-ink hover:bg-surface-2"
            >
              {e.name}
            </a>
          ))}
          <button
            type="button"
            role="menuitem"
            onClick={onCopySshConfig}
            className="flex min-h-11 w-full items-center gap-1.5 border-t border-line px-4 text-left font-mono text-ui-meta text-ink-2 hover:bg-surface-2"
          >
            <Copy className="h-4 w-4" />
            Copy hutch ssh-config
          </button>
        </div>
      )}
    </div>
  );
}

function ActionButton({
  icon,
  label,
  badge,
  disabled,
  title,
  onClick,
}: {
  icon: React.ReactNode;
  label: string;
  badge?: string | undefined;
  disabled?: boolean | undefined;
  title?: string | undefined;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      disabled={disabled}
      title={title}
      onClick={onClick}
      className="inline-flex h-11 items-center gap-2.5 rounded-[2px] border border-transparent px-4 text-ui-body text-ink hover:border-line-2 hover:bg-surface-2 disabled:opacity-40"
    >
      <span className="text-ink-2">{icon}</span>
      <span>{label}</span>
      {badge && (
        <span className="rounded-[2px] border border-line-2 px-1.5 py-0.2 font-mono text-ui-meta text-ink-2">
          {badge}
        </span>
      )}
    </button>
  );
}

function MetaItem({
  label,
  mono,
  children,
}: {
  label: string;
  mono?: boolean | undefined;
  children: React.ReactNode;
}) {
  return (
    <div className="min-w-0">
      <div className="text-ui-meta text-ink-3">{label}</div>
      <div className={`mt-1.5 truncate text-ui-body text-ink ${mono ? "font-mono text-ui-body" : ""}`}>
        {children}
      </div>
    </div>
  );
}
