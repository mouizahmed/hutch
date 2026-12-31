import { useEffect, useRef, useState, type ReactNode, type SyntheticEvent } from "react";
import { BucketDialog, type BlockerLinks, type BucketDialogName } from "./BucketDialogs";
import { SealAuthModal } from "./AuthForms";
import { GitHubAccounts, GitHubSkeleton } from "./GitHubAccounts";
import { ProfileBar } from "./ProfileBar";
import { MCPServersCards } from "./MCPServersCards";
import { AgentsAuthCards, AgentsTabs, ProvidersSkeleton, type AgentsTab } from "./AgentsAuthCards";
import { OAuthLoginModal } from "./OAuthWizard";
import { MakeLeadModal, ModalFrame } from "./Modals";
import { DataRow, DataTable } from "./DataTable";
import { Button as AriaButton, Cell, Menu, MenuItem, MenuTrigger, Popover } from "react-aria-components";
import { TailnetPanel } from "./TailnetPanel";
import {
  PixelChevronRight as ChevronRight,
  PixelCheck as Check,
  PixelCopy as Copy,
  PixelMore as More,
  PixelPause as Pause,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelServer as Server,
  PixelTrash as Trash2,
  PixelWarning as Warning,
} from "./PixelIcons";
import {
  api,
  type Box,
  type BucketInfo,
  type ConfigDoc,
  type Configs,
  type DoctorCheck,
  type DoctorResult,
  type GCResult,
  type Environment,
  type PublicIdentity,
  type Webhook,
  type Worker,
  type WorkerMetricSample,
  WEBHOOK_EVENTS,
  errText,
  type AgentInfo,
  type Provider,
} from "../lib/api";
import { copyText } from "../lib/clipboard";
import { useLoad, type Load } from "../lib/hooks";
import { uploading } from "../lib/bucket";
import { modelEfforts, type ProfileModels } from "../lib/models";
import { isBehindLead } from "../lib/fleet";
import { partitionMachineOverrides } from "../lib/configEffective";
import { PageTabs, TabSection } from "./PageTabs";
import { FoldedRows, FoldingCard } from "./Sections";
import { ActionItem, ActionMenu } from "./Menus";
import { SettingsTab } from "./SettingsTab";
import { normalizeIdentityHost, parseIdentityHosts, setIdentityHosts } from "../lib/identityConfig";
import { appendWorkerSample, diskUsedPercent, sparklinePoints, trimMetricWindow } from "../lib/machineMetrics";
import { SkeletonField, SkeletonLine, SkeletonList, SkeletonText, Spinner } from "./Loading";

export interface EventRow {
  ts: string;
  type: string;
  subject: string;
  detail: string;
}

function formatGiB(mib: number): string {
  return `${(mib / 1024).toFixed(1)} GiB`;
}

function formatBytesGiB(bytes?: number): string {
  if (!bytes || bytes <= 0) return "0 GiB";
  return `${(bytes / 1024 ** 3).toFixed(0)} GiB`;
}

function formatUploadTime(iso?: string): string {
  if (!iso) return "None yet";
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const secs = Math.max(0, Math.floor((Date.now() - ts) / 1000));
  const rel =
    secs < 60
      ? "just now"
      : secs < 3600
        ? `${Math.floor(secs / 60)}m ago`
        : secs < 86400
          ? `${Math.floor(secs / 3600)}h ago`
          : `${Math.floor(secs / 86400)}d ago`;
  return `${rel} · ${new Date(ts).toLocaleString()}`;
}

function BucketGC({ onCollected }: { onCollected: () => void }) {
  const [report, setReport] = useState<{ dryRun: boolean; result: GCResult } | null>(null);
  const [busy, setBusy] = useState<"preview" | "delete" | null>(null);
  const [error, setError] = useState<string | null>(null);

  async function collect(dryRun: boolean) {
    setBusy(dryRun ? "preview" : "delete");
    setError(null);
    setReport(null);
    try {
      const result = await api.collectGarbage(dryRun);
      setReport({ dryRun, result });
      if (!dryRun) onCollected();
    } catch (err) {
      setError(errText(err, dryRun ? "Failed to preview garbage collection" : "Garbage collection failed"));
    } finally {
      setBusy(null);
    }
  }

  const preview = report?.dryRun && report.result.pruned + report.result.deleted > 0;

  return (
    <div className="flex flex-wrap items-center justify-between gap-3 border-t-2 border-bg px-5 py-3">
      <div>
        <div className="text-ui-body font-medium text-ink">Garbage collection</div>
        <div role="status" className="text-ui-body text-ink-2">
          {report && (
            <>
              {report.dryRun ? "Would delete" : "Deleted"}{" "}
              {report.result.pruned} backup {report.result.pruned === 1 ? "manifest" : "manifests"} and{" "}
              {report.result.deleted} {report.result.deleted === 1 ? "chunk" : "chunks"}{" "}
              ({(report.result.pruned_bytes + report.result.bytes).toLocaleString()} bytes).
            </>
          )}
          {busy === "preview" && (
            <span className="inline-flex items-center gap-2">
              <Spinner />
              Checking the bucket…
            </span>
          )}
          {busy === "delete" && (
            <span className="inline-flex items-center gap-2">
              <Spinner />
              Deleting eligible objects…
            </span>
          )}
        </div>
        {error && <div role="alert" className="text-ui-body text-err">{error}</div>}
      </div>
      <div className="flex flex-wrap gap-2">
        {preview ? (
          <>
            <button type="button" className="ui-button-secondary px-4 disabled:opacity-60" onClick={() => setReport(null)}>
              Cancel
            </button>
            <button type="button" className="ui-button border border-err-line bg-err-bg px-4 text-err" onClick={() => void collect(false)}>
              Confirm deletion
            </button>
          </>
        ) : (
          <button type="button" className="ui-button-secondary px-4 disabled:opacity-60" disabled={busy !== null} onClick={() => void collect(true)}>
            Preview cleanup
          </button>
        )}
      </div>
    </div>
  );
}

/** BucketPanel shows where boxes are backed up, and collects what nothing uses. */
function BucketPanel({
  bucket,
  loading,
  error,
  links,
  onChanged,
  onSwitched,
}: {
  bucket: BucketInfo | null;
  loading: boolean;
  error: string | null;
  links: BlockerLinks;
  onChanged: () => void;
  onSwitched: (answer: BucketInfo) => void;
}) {
  const [dialog, setDialog] = useState<BucketDialogName | null>(null);
  // Outside the cards below: a dialog stays while they change under it.
  const withDialog = (card: ReactNode) => (
    <>
      {card}
      {dialog && bucket && (
        <BucketDialog name={dialog} bucket={bucket} links={links} onChanged={onChanged} onSwitched={onSwitched} onClose={() => setDialog(null)} />
      )}
    </>
  );

  if (loading && !bucket) {
    return (
      <div role="status" aria-label="Loading backup bucket" className="rounded-[2px] bg-surface">
        <div className="ui-card-header">
          <div className="flex items-center gap-2.5">
            <span className="skeleton h-2 w-2 rounded-full" aria-hidden />
            <span className="text-ui-section font-medium text-ink">Backup bucket</span>
            <SkeletonLine width="96px" />
          </div>
        </div>
        <div className="grid grid-cols-2 gap-5 p-5 sm:grid-cols-3 lg:grid-cols-5">
          {["Provider", "Bucket", "Versioning", "Object Lock", "Last successful upload"].map((name, i) => (
            <div key={name}>
              <div className="text-ui-meta text-ink-3">{name}</div>
              <SkeletonLine width="72%" className="mt-2.5" />
              {(i === 0 || i === 4) && <SkeletonLine width="86%" className="mt-2.5 mb-1 opacity-60" />}
            </div>
          ))}
        </div>
        <div className="flex items-center justify-between gap-3 border-t-2 border-bg px-5 py-3">
          <div className="text-ui-body font-medium text-ink">Garbage collection</div>
          <SkeletonField width="148px" />
        </div>
      </div>
    );
  }
  // Ahead of the error: while hutchd is down, reading it again fails.
  if (bucket?.restarting) {
    return withDialog(
      <div role="status" className="flex items-start gap-3 rounded-[2px] bg-surface px-5 py-4">
        <Spinner className="mt-0.5 shrink-0 text-warn-dot" />
        <div>
          <div className="text-ui-body font-medium break-words text-ink">
            {bucket.configured ? `Changing the bucket to ${bucket.name}…` : "Disconnecting the bucket…"}
          </div>
          <p className="mt-1 text-ui-body text-ink-2">
            hutchd is restarting, and this page comes back by itself. Boxes keep running. If it takes more than a minute, restart hutchd.
          </p>
        </div>
      </div>,
    );
  }
  if (error) {
    return (
      <div className="rounded-[2px] border border-err-line bg-err-bg px-5 py-4 text-ui-body text-err">
        {error}
      </div>
    );
  }
  if (!bucket) return null;

  if (!bucket.configured) {
    return withDialog(
      <div className="flex flex-wrap items-center justify-between gap-4 rounded-[2px] border border-warn bg-surface-2 px-5 py-4">
        <div className="flex items-start gap-3">
          <Warning className="mt-0.5 h-5 w-5 shrink-0 text-warn" />
          <div>
            <div className="text-ui-body font-medium text-ink">No backup bucket configured</div>
            <p className="mt-1 text-ui-body text-ink-2">
              Losing this machine loses its boxes and templates.
            </p>
          </div>
        </div>
        <button type="button" onClick={() => setDialog("setup")} className="ui-button-primary px-4">
          Set up backups
        </button>
      </div>,
    );
  }

  const dotClass = !bucket.healthy ? "bg-err" : bucket.warning ? "bg-warn-dot" : "bg-ok-dot";
  const versioningLabel = bucket.versioning || "unknown";

  return withDialog(
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div className="flex items-center gap-2.5">
          <span className={`h-2 w-2 rounded-full ${dotClass}`} />
          <span className="text-ui-section font-medium text-ink">Backup bucket</span>
          <span className="font-mono text-ui-body font-semibold text-ink">{bucket.name}</span>
        </div>
        <span className="font-mono text-ui-meta text-ink-3">
          CLI: hutch machine bucket
        </span>
      </div>
      <div className="grid grid-cols-2 gap-5 p-5 sm:grid-cols-3 lg:grid-cols-5">
        <div>
          <div className="text-ui-meta text-ink-3">Provider</div>
          <div className="mt-1 text-ui-body text-ink">{bucket.provider || "S3-compatible"}</div>
          {(bucket.endpoint || bucket.region) && (
            <div className="mt-0.5 truncate font-mono text-ui-meta text-ink-3" title={bucket.endpoint || bucket.region}>
              {[bucket.region, bucket.endpoint].filter(Boolean).join(" · ")}
            </div>
          )}
        </div>
        <div>
          <div className="text-ui-meta text-ink-3">Bucket</div>
          <div className="mt-1 font-mono text-ui-body text-ink">{bucket.name}</div>
        </div>
        <div>
          <div className="text-ui-meta text-ink-3">Versioning</div>
          <div className="mt-1 inline-flex items-center gap-1.5 font-mono text-ui-body text-ink">
            <span
              className={`h-1.5 w-1.5 rounded-full ${
                versioningLabel === "enabled" ? "bg-ok-dot" : versioningLabel === "unknown" ? "bg-ink-3" : "bg-warn-dot"
              }`}
            />
            {versioningLabel}
          </div>
        </div>
        <div>
          <div className="text-ui-meta text-ink-3">Object Lock</div>
          <div className="mt-1 inline-flex items-center gap-1.5 font-mono text-ui-body text-ink">
            <span className={`h-1.5 w-1.5 rounded-full ${bucket.object_lock ? "bg-ok-dot" : "bg-ink-3"}`} />
            {bucket.object_lock ? "enabled" : versioningLabel === "unknown" ? "unknown" : "off"}
          </div>
        </div>
        <div>
          <div className="text-ui-meta text-ink-3">Last successful upload</div>
          <div className="mt-1 font-mono text-ui-body text-ink">{formatUploadTime(bucket.last_upload)}</div>
        </div>
      </div>
      {bucket.backups && (
        <div className="border-t-2 border-bg px-5 py-3">
          <div className="flex flex-wrap gap-x-6 gap-y-1 text-ui-body text-ink">
            {(
              [
                [bucket.backups.boxes, "boxes"],
                [bucket.backups.snapshots, "snapshots"],
                [bucket.backups.template_versions, "template versions"],
              ] as const
            ).map(([n, what]) => (
              <span key={what}>
                {n.backed_up} of {n.total} {what} backed up
              </span>
            ))}
          </div>
          <p className="mt-1 text-ui-meta text-ink-3">A running box is backed up as of its last checkpoint.</p>
        </div>
      )}
      <div className="flex flex-wrap items-center justify-between gap-3 border-t-2 border-bg px-5 py-3">
        <div className="text-ui-body font-medium text-ink">Access key and passphrase</div>
        <div className="flex flex-wrap gap-2">
          {(
            [
              ["key", "Replace key"],
              ["passphrase", "Change passphrase"],
              ["check", "Check passphrase"],
            ] as const
          ).map(([name, label]) => (
            <button key={name} type="button" onClick={() => setDialog(name)} className="ui-button-secondary px-4">
              {label}
            </button>
          ))}
        </div>
      </div>
      <div className="flex flex-wrap items-center justify-between gap-3 border-t-2 border-bg px-5 py-3">
        <div className="text-ui-body font-medium text-ink">Change or disconnect</div>
        <div className="flex flex-wrap gap-2">
          <button type="button" onClick={() => setDialog("change")} className="ui-button-secondary px-4">
            Change bucket
          </button>
          <button type="button" onClick={() => setDialog("disconnect")} className="ui-button-secondary px-4">
            Disconnect
          </button>
        </div>
      </div>
      <BucketGC onCollected={onChanged} />
      {bucket.warning && (
        <div
          className={`flex items-center gap-2 border-t-2 border-bg px-5 py-3 text-ui-body ${
            bucket.healthy ? "bg-surface-2 text-warn" : "bg-err-bg text-err"
          }`}
        >
          <Warning className="h-5 w-5 shrink-0" />
          <span>{bucket.warning}</span>
        </div>
      )}
    </div>,
  );
}

const maxLogLines = 1000;

/** MachineLogs shows a machine's hutchd log: its recent lines, then new ones as they come. */
function MachineLogs({ id }: { id: string }) {
  const [lines, setLines] = useState<string[]>([]);
  const [error, setError] = useState("");
  const box = useRef<HTMLPreElement>(null);

  useEffect(() => {
    const es = new EventSource(`/v1/workers/${encodeURIComponent(id)}/logs?follow=true`, { withCredentials: true });
    // Each connection starts with the recent lines again, so a reconnect starts over.
    es.onopen = () => setLines([]);
    es.addEventListener("log", (e) => {
      setError("");
      setLines((l) => [...l, (e as MessageEvent<string>).data].slice(-maxLogLines));
    });
    es.addEventListener("error", (e) => {
      // A named error event carries the machine's message; a dropped connection retries.
      const data = (e as MessageEvent<string | undefined>).data;
      if (data) {
        try {
          setError((JSON.parse(data) as { error: string }).error);
        } catch {
          setError(data);
        }
        es.close();
      }
    });
    return () => es.close();
  }, [id]);

  useEffect(() => {
    const el = box.current;
    if (el && el.scrollHeight - el.scrollTop - el.clientHeight < 80) el.scrollTop = el.scrollHeight;
  }, [lines]);

  return (
    <div className="border-t-2 border-bg p-5">
      {error && <div className="mb-2 text-ui-body text-err">{error}</div>}
      <pre
        ref={box}
        className="h-72 overflow-auto rounded-[2px] bg-surface-2 p-3 font-mono text-ui-meta leading-[1.5] whitespace-pre-wrap text-ink-2"
      >
        {lines.length > 0 ? (
          lines.join("\n")
        ) : (
          <span className="inline-flex items-center gap-2 text-ink-3">
            <Spinner />
            Waiting for hutchd's log…
          </span>
        )}
      </pre>
    </div>
  );
}

function DoctorStatusBadge({ status }: { status: DoctorCheck["status"] }) {
  const style =
    status === "ok"
      ? "border-line-2 text-ok"
      : status === "warn"
        ? "border-warn text-warn"
        : "border-err-line bg-err-bg text-err";
  return (
    <span className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-ui-caption uppercase ${style}`}>
      {status}
    </span>
  );
}

function DoctorRow({ check: c }: { check: DoctorCheck }) {
  return (
    <div className="px-5 py-3.5 text-ui-body">
      <div className="flex flex-wrap items-center gap-2">
        <DoctorStatusBadge status={c.status} />
        <span className="font-mono font-medium text-ink">{c.name}</span>
        {c.area && <span className="font-mono text-ui-meta text-ink-3">{c.area}</span>}
      </div>
      {c.detail && <div className="mt-1 break-words text-ink-2">{c.detail}</div>}
      {c.fix && <div className="mt-1 break-words font-mono text-ui-meta text-ink-3">Fix: {c.fix}</div>}
    </div>
  );
}

/** MachineDoctorPanel lists the checks to act on, failures first; the ones that passed are folded. */
function MachineDoctorPanel({ load, onRerun }: { load: Load<DoctorResult | null>; onRerun: () => void }) {
  const doctor = load.data ?? null;
  const loading = load.status === "loading";
  const checks = doctor?.checks ?? [];
  const passed = checks.filter((c) => c.status === "ok");
  const warned = checks.filter((c) => c.status === "warn");
  const failed = checks.filter((c) => c.status === "fail");
  const row = (c: DoctorCheck, i: number) => <DoctorRow key={`${c.area}-${c.name}-${i}`} check={c} />;

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        {doctor ? (
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 font-mono text-ui-meta text-ink-3">
            <span className={failed.length > 0 ? "text-err" : ""}>{failed.length} failed</span>
            <span>·</span>
            <span className={warned.length > 0 ? "text-warn" : ""}>{warned.length} to look at</span>
            <span>·</span>
            <span className="text-ok">{passed.length} passed</span>
            {doctor.version && <span className="break-all max-md:hidden">· hutchd {doctor.version}</span>}
          </div>
        ) : loading ? (
          <SkeletonLine width="200px" />
        ) : (
          <span />
        )}
        <button
          type="button"
          disabled={loading}
          onClick={onRerun}
          className="inline-flex ui-button-secondary items-center gap-1.5 px-4 disabled:opacity-45"
        >
          <RefreshCw className={`h-4 w-4 ${loading ? "animate-spin" : ""}`} />
          {loading ? "Running..." : "Re-run"}
        </button>
      </div>
      <div className="divide-y-2 divide-bg">
        {load.status === "error" && (
          <div role="alert" className="px-5 py-3.5 text-ui-body text-err">
            {load.error}
          </div>
        )}
        {!doctor && loading && <SkeletonList rows={3} rowClassName="px-5 py-4" />}
        {doctor && checks.length === 0 && <div className="p-8 text-center text-ui-body text-ink-3">No checks returned.</div>}
        {[...failed, ...warned].map(row)}
        {passed.length > 0 && <FoldedRows title={`Passed (${passed.length})`}>{passed.map(row)}</FoldedRows>}
      </div>
    </div>
  );
}

function Sparkline({
  values,
  stroke,
  maxFloor = 1,
  label,
}: {
  values: number[];
  stroke: string;
  maxFloor?: number;
  label: string;
}) {
  const pts = sparklinePoints(values, 140, 48, maxFloor);
  return (
    <svg
      viewBox="0 0 140 48"
      preserveAspectRatio="none"
      role="img"
      aria-label={label}
      className="mt-1.5 h-12 w-full rounded-[1px] border border-line bg-surface-2"
    >
      {pts && <polygon fill={stroke} fillOpacity="0.15" points={`0,48 ${pts} 140,48`} />}
      {pts && (
        <polyline
          fill="none"
          stroke={stroke}
          strokeWidth="1.5"
          vectorEffect="non-scaling-stroke"
          strokeLinejoin="round"
          strokeLinecap="round"
          points={pts}
        />
      )}
    </svg>
  );
}

/** A machine's last hour on its way. */
function SparklinesSkeleton() {
  return (
    <div role="status" aria-label="Loading metrics" className="grid grid-cols-1 gap-4 border-t-2 border-bg px-5 py-3.5 sm:grid-cols-3">
      {["Load 1m (1h)", "Memory PSI some10 (1h)", "Disk used % (1h)"].map((name) => (
        <div key={name}>
          <div className="font-mono text-ui-caption text-ink-3">{name}</div>
          <SkeletonLine className="mt-1.5 h-12 opacity-40" />
        </div>
      ))}
    </div>
  );
}

function workerTelemetryKey(w: Worker): string {
  return JSON.stringify([w.online, w.used_mib ?? 0, w.load ?? null, w.mem_pressure ?? null, w.disk ?? null]);
}
const MACHINE_TABS = ["machines", "backups", "tailscale", "doctor"] as const;

export function MachinesPage({
  tab,
  onTab,
  loaded = true,
  workers,
  boxes,
  canLogs,
  onAddMachine,
  onUpgrade,
  onReload,
  onLeadMoved,
  onNotify,
  onNavigate,
  onOpenOperation,
}: {
  tab: string | undefined;
  onTab: (tab: string) => void;
  loaded?: boolean | undefined;
  workers: Worker[];
  boxes: Box[];
  /** The token may read hutchd's log, upgrade machines, hand the lead over, run machine doctor, and manage the tailnet (admin, non-environment). */
  canLogs: boolean;
  onAddMachine: () => void;
  onUpgrade: (version?: string) => void;
  onReload: () => void;
  /** The console reached the new lead after a handover: load everything from it again. */
  onLeadMoved: () => void;
  onNotify: (msg: string) => void;
  onNavigate: BlockerLinks["onNavigate"];
  onOpenOperation: BlockerLinks["onOpenOperation"];
}) {
  const [customSize, setCustomSize] = useState<{ cpu: number; memMiB: number }>();
  const [capacity, reloadCapacity] = useLoad(() => api.listSizes(customSize), [customSize], "Failed to load box sizes");
  useEffect(() => {
    const timer = window.setInterval(() => void reloadCapacity(), 10_000);
    return () => window.clearInterval(timer);
  }, [reloadCapacity]);

  const [busyId, setBusyId] = useState<string | null>(null);
  const [logsId, setLogsId] = useState<string | null>(null);
  const [metricsByWorker, setMetricsByWorker] = useState<Record<string, WorkerMetricSample[]>>({});
  const lastSampleKeyRef = useRef<Record<string, string>>({});
  const workerIdsKey = workers.map((w) => w.id).sort().join(",");
  const lead = workers.find((w) => w.lead);
  const behindCount = workers.filter((w) => isBehindLead(w, lead)).length;
  const [upgradeOpen, setUpgradeOpen] = useState(false);
  const [upgradeVersion, setUpgradeVersion] = useState("");
  const [leadTarget, setLeadTarget] = useState<Worker | null>(null);
  const [doctorLoad, reloadDoctor] = useLoad(
    () => (canLogs ? api.doctor() : Promise.resolve<DoctorResult | null>(null)),
    [canLogs],
    "Failed to run machine doctor",
    "doctor",
  );
  const [bucketLoad, reloadBucket, putBucket] = useLoad(
    () => (canLogs ? api.getBucket() : Promise.resolve<BucketInfo | null>(null)),
    [canLogs],
    "Failed to load backup bucket",
    "bucket",
  );

  useEffect(() => {
    if (!workerIdsKey) return;
    let cancelled = false;
    const ids = workerIdsKey.split(",");
    void Promise.all(
      ids.map(async (id) => {
        try {
          const res = await api.getWorkerMetrics(id);
          return [id, trimMetricWindow(res.samples)] as const;
        } catch {
          return [id, null] as const;
        }
      }),
    ).then((results) => {
      if (cancelled) return;
      setMetricsByWorker((prev) => {
        const next = { ...prev };
        for (const [id, samples] of results) next[id] = samples ?? prev[id] ?? [];
        return next;
      });
    });
    return () => {
      cancelled = true;
    };
  }, [workerIdsKey]);

  useEffect(() => {
    const changed: Worker[] = [];
    for (const w of workers) {
      const key = workerTelemetryKey(w);
      if (lastSampleKeyRef.current[w.id] === undefined) {
        lastSampleKeyRef.current[w.id] = key;
        continue;
      }
      if (lastSampleKeyRef.current[w.id] !== key) {
        lastSampleKeyRef.current[w.id] = key;
        changed.push(w);
      }
    }
    if (changed.length === 0) return;
    const now = Date.now();
    setMetricsByWorker((prev) => {
      const next = { ...prev };
      for (const w of changed) {
        next[w.id] = appendWorkerSample(prev[w.id] ?? [], w, now);
      }
      return next;
    });
  }, [workers]);

  const toggleDrain = async (w: Worker) => {
    setBusyId(w.id);
    try {
      await api.drainWorker(w.id, !w.draining);
      onNotify(w.draining ? `Resumed placement on ${w.name}` : `Draining ${w.name} — no new boxes will be placed there`);
      onReload();
      void reloadCapacity();
    } catch (err) {
      onNotify(errText(err, "Failed to update machine state"));
    } finally {
      setBusyId(null);
    }
  };

  const handleRemove = async (w: Worker) => {
    if (!window.confirm(`Remove machine "${w.name}" from the fleet?`)) return;
    setBusyId(w.id);
    try {
      await api.removeWorker(w.id, !w.online);
      onNotify(`Removed machine ${w.name}`);
      onReload();
      void reloadCapacity();
    } catch (err) {
      onNotify(errText(err, "Failed to remove machine"));
    } finally {
      setBusyId(null);
    }
  };

  const active = canLogs ? (MACHINE_TABS.find((id) => id === tab) ?? "machines") : "machines";
  const checks = doctorLoad.data?.checks ?? [];
  const failed = checks.filter((c) => c.status === "fail").length;
  const warned = checks.filter((c) => c.status === "warn").length;
  const bucket = bucketLoad.data;
  const bucketFailed = !bucket?.restarting && (bucketLoad.status === "error" || (bucket?.configured && !bucket.healthy));
  const bucketWarns = !bucket?.restarting && bucket && (!bucket.configured || bucket.warning);
  // Read again until hutchd is back from a change, and while the counts move.
  const readAgain = !!bucket && (!!bucket.restarting || (active === "backups" && uploading(bucket)));
  useEffect(() => {
    if (!readAgain) return;
    let busy = false;
    const timer = window.setInterval(() => {
      if (busy || document.hidden) return;
      busy = true;
      void reloadBucket().finally(() => (busy = false));
    }, 3000);
    return () => window.clearInterval(timer);
  }, [readAgain, reloadBucket]);

  const machines = (
    <div>
      {canLogs && upgradeOpen && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            setUpgradeOpen(false);
            onUpgrade(upgradeVersion.trim() || undefined);
          }}
          className="mb-5 flex flex-wrap items-end justify-between gap-2 rounded-[2px] bg-surface p-4"
        >
          <div className="min-w-[240px] flex-1">
            <label htmlFor="upgrade-version" className="ui-label">
              Target release version
            </label>
            <input
              id="upgrade-version"
              type="text"
              value={upgradeVersion}
              onChange={(e) => setUpgradeVersion(e.target.value)}
              placeholder={lead?.version || "v0.3.0"}
              className="ui-input w-full"
            />
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => setUpgradeOpen(false)}
              className="ui-button-secondary px-3.5"
            >
              Cancel
            </button>
            <button
              type="submit"
              className="ui-button-primary px-4"
            >
              Start upgrade
            </button>
          </div>
        </form>
      )}

      <div className="space-y-4">
        {!loaded ? (
          <div role="status" aria-label="Loading machines" className="rounded-[2px] bg-surface">
            <div className="ui-card-header">
              <div className="flex items-center gap-2.5">
                <span className="skeleton h-2 w-2 rounded-full" aria-hidden />
                <SkeletonLine width="72px" />
                <SkeletonLine width="38px" className="h-[20px] opacity-60" />
                <SkeletonLine width="260px" className="opacity-60 max-sm:hidden" />
              </div>
              <div className="flex gap-2">
                <SkeletonField width="112px" />
                <SkeletonField width="64px" />
                <SkeletonField width="70px" />
              </div>
            </div>
            <div className="grid grid-cols-1 gap-5 p-5 sm:grid-cols-3">
              {["CPU & boxes", "Memory", "Disk"].map((name) => (
                <div key={name}>
                  <div className="text-ui-meta text-ink-3">{name}</div>
                  <SkeletonLine width="78%" className="mt-2.5" />
                  <SkeletonLine width="60%" className="mt-3 mb-1 opacity-60" />
                </div>
              ))}
            </div>
            <SparklinesSkeleton />
          </div>
        ) : workers.length === 0 ? (
          <div className="rounded-[2px] bg-surface p-8 text-center text-ui-body text-ink-3">
            No worker machines connected.
          </div>
        ) : (
          workers.map((w) => {
            const sshHost = w.ssh || w.name;
            const sshCommand = /^[\w@.:][\w@.:/-]*$/.test(sshHost)
              ? `ssh ${sshHost}`
              : `ssh -- '${sshHost.replaceAll("'", "'\\''")}'`;
            const hosted = boxes.filter((b) => b.machine === w.name || b.worker === w.id);
            const running = hosted.filter((b) => b.state === "running").length;
            const totalMem = Math.max(1, w.mem_mib);
            const usedPct = Math.min(100, Math.round(((w.used_mib ?? 0) / totalMem) * 100));
            const resPct = Math.min(100, Math.round(((w.reserved_mib ?? 0) / totalMem) * 100));
            const diskTotal = w.disk?.total ?? 0;
            const diskFree = w.disk?.free ?? 0;
            const diskUsedPct = diskUsedPercent(w.disk);
            const samples = metricsByWorker[w.id] ?? [];
            const loadSeries = samples.map((s) => s.load?.load1 ?? 0);
            const psiSeries = samples.map((s) => s.mem_pressure?.some_avg10 ?? 0);
            const diskSeries = samples.map((s) => diskUsedPercent(s.disk));
            const loadPeak = loadSeries.length > 0 ? Math.max(...loadSeries) : (w.load?.load1 ?? 0);
            const psiPeak = psiSeries.length > 0 ? Math.max(...psiSeries) : (w.mem_pressure?.some_avg10 ?? 0);
            const psiSome = w.mem_pressure?.some_avg10;

            return (
              <div key={w.id} className="rounded-[2px] bg-surface">
                <FoldingCard
                  id={`machine.${w.id}`}
                  startOpen={workers.length <= 3}
                  title={
                    <span className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2.5 gap-y-1">
                      <span className={`h-2 w-2 shrink-0 rounded-full ${w.online ? "bg-ok-dot" : "bg-err"}`} />
                      <span className="font-mono text-ui-body font-semibold text-ink">{w.name}</span>
                      {w.lead && (
                        <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-caption text-ink-2">
                          lead
                        </span>
                      )}
                      {w.draining && (
                        <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-ui-caption text-warn">
                          draining
                        </span>
                      )}
                      {isBehindLead(w, lead) && (
                        <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-ui-caption text-warn">
                          behind lead
                        </span>
                      )}
                      <span className="hidden font-mono text-ui-meta font-normal break-all text-ink-3 group-aria-expanded:inline">
                        {w.class || w.arch || "linux"} · {w.version || "dev"}
                      </span>
                      <span className="font-mono text-ui-meta font-normal text-ink-2 group-aria-expanded:hidden">
                        {running} running · {formatGiB(w.used_mib ?? 0)} / {formatGiB(w.mem_mib)}
                        {diskTotal > 0 && ` · disk ${diskUsedPct.toFixed(0)}%`}
                      </span>
                    </span>
                  }
                  actions={
                    <>
                      {canLogs && isBehindLead(w, lead) && (
                        <button
                          type="button"
                          onClick={() => onUpgrade(lead?.version)}
                          className="ui-button-primary px-4"
                        >
                          Upgrade
                        </button>
                      )}
                      <button
                        type="button"
                        aria-label={`Copy SSH for ${w.name}`}
                        onClick={() => void copyText(sshCommand).then(() => onNotify(`Copied ${sshCommand}`),
                          (err: unknown) => onNotify(errText(err, "Failed to copy command")))}
                        className="inline-flex ui-button-secondary items-center gap-1.5 px-4"
                      >
                        <Copy className="h-4 w-4" />
                        Copy SSH
                      </button>
                      {canLogs && w.online && (
                        <button
                          type="button"
                          onClick={() => setLogsId(logsId === w.id ? null : w.id)}
                          className="ui-button-secondary px-4"
                        >
                          {logsId === w.id ? "Hide logs" : "Logs"}
                        </button>
                      )}
                      <ActionMenu label={`More actions for ${w.name}`} disabled={busyId === w.id} trigger={<More className="h-5 w-5 text-ink-2" />}>
                        {canLogs && !w.lead && w.online && (
                          <ActionItem
                            icon={<Server />}
                            label="Make lead"
                            disabled={!!lead && w.version !== lead.version}
                            {...(lead && w.version !== lead.version ? { hint: `Upgrade it to ${lead.version ?? "the lead's version"} first` } : {})}
                            onAction={() => setLeadTarget(w)}
                          />
                        )}
                        <ActionItem icon={w.draining ? <Play /> : <Pause />} label={w.draining ? "Undrain" : "Drain"} onAction={() => void toggleDrain(w)} />
                        {!w.lead && <ActionItem icon={<Trash2 />} label="Remove" danger onAction={() => void handleRemove(w)} />}
                      </ActionMenu>
                    </>
                  }
                >
                <div className="grid grid-cols-1 gap-5 p-5 sm:grid-cols-3">
                  <div>
                    <div className="text-ui-meta text-ink-3">CPU &amp; boxes</div>
                    <div className="mt-1 font-mono text-ui-body text-ink">
                      {w.cpus} cores · {running} running / {hosted.length} total
                    </div>
                    <div className="mt-1.5 font-mono text-ui-meta text-ink-2">
                      {w.load
                        ? `load ${w.load.load1.toFixed(2)} / ${w.load.load5.toFixed(2)} / ${w.load.load15.toFixed(2)}`
                        : "load —"}
                    </div>
                  </div>
                  <div>
                    <div className="flex items-center justify-between text-ui-meta text-ink-3">
                      <span>Memory</span>
                      <span className="font-mono text-ink-2">
                        {formatGiB(w.used_mib ?? 0)} / {formatGiB(w.reserved_mib ?? 0)} res / {formatGiB(w.mem_mib)}
                      </span>
                    </div>
                    <div className="relative mt-2 h-1.5 overflow-hidden rounded-[1px] bg-surface-2">
                      <div className="absolute inset-y-0 left-0 bg-accent-line/40" style={{ width: `${resPct}%` }} />
                      <div className="absolute inset-y-0 left-0 bg-accent" style={{ width: `${usedPct}%` }} />
                    </div>
                    <div
                      className={`mt-1.5 font-mono text-ui-meta ${
                        psiSome !== undefined && psiSome >= 10
                          ? "text-err"
                          : psiSome !== undefined && psiSome >= 5
                            ? "text-warn"
                            : "text-ink-3"
                      }`}
                    >
                      {w.mem_pressure
                        ? `PSI some ${w.mem_pressure.some_avg10.toFixed(2)}% · full ${w.mem_pressure.full_avg10.toFixed(2)}%`
                        : "PSI unavailable"}
                    </div>
                  </div>
                  <div>
                    <div className="flex items-center justify-between text-ui-meta text-ink-3">
                      <span>Disk</span>
                      <span className="font-mono text-ink-2">
                        {diskTotal > 0
                          ? `${diskUsedPct.toFixed(0)}% used · ${formatBytesGiB(diskFree)} free / ${formatBytesGiB(diskTotal)}`
                          : "—"}
                      </span>
                    </div>
                    {diskTotal > 0 && (
                      <div className="mt-2 h-1.5 overflow-hidden rounded-[1px] bg-surface-2">
                        <div
                          className={`h-full ${diskUsedPct >= 90 ? "bg-err" : diskUsedPct >= 80 ? "bg-warn-dot" : "bg-ok-dot"}`}
                          style={{ width: `${Math.min(100, Math.round(diskUsedPct))}%` }}
                        />
                      </div>
                    )}
                  </div>
                </div>
                {!metricsByWorker[w.id] && w.online && <SparklinesSkeleton />}
                {samples.length > 0 && (
                  <div className="grid grid-cols-1 gap-4 border-t-2 border-bg px-5 py-3.5 sm:grid-cols-3">
                    <div>
                      <div className="flex items-center justify-between font-mono text-ui-caption text-ink-3">
                        <span>Load 1m (1h)</span>
                        <span>peak {loadPeak.toFixed(2)}</span>
                      </div>
                      <Sparkline
                        values={loadSeries}
                        stroke="var(--err)"
                        maxFloor={Math.max(1, w.cpus)}
                        label={`${w.name} 1h CPU load history`}
                      />
                    </div>
                    <div>
                      <div className="flex items-center justify-between font-mono text-ui-caption text-ink-3">
                        <span>Memory PSI some10 (1h)</span>
                        <span>peak {psiPeak.toFixed(2)}%</span>
                      </div>
                      <Sparkline
                        values={psiSeries}
                        stroke={psiPeak >= 10 ? "var(--err)" : psiPeak >= 5 ? "var(--warn)" : "var(--accent)"}
                        maxFloor={10}
                        label={`${w.name} 1h memory pressure history`}
                      />
                    </div>
                    <div>
                      <div className="flex items-center justify-between font-mono text-ui-caption text-ink-3">
                        <span>Disk used % (1h)</span>
                        <span>{diskUsedPct.toFixed(0)}%</span>
                      </div>
                      <Sparkline
                        values={diskSeries}
                        stroke={diskUsedPct >= 90 ? "var(--err)" : diskUsedPct >= 80 ? "var(--warn)" : "var(--ok-dot)"}
                        maxFloor={100}
                        label={`${w.name} 1h disk use history`}
                      />
                    </div>
                  </div>
                )}
                </FoldingCard>
                {logsId === w.id && <MachineLogs id={w.id} />}
              </div>
            );
          })
        )}
        {(!loaded || workers.length > 0) && (
          <FoldingCard id="box-sizes" title="Box sizes" startOpen>
            <div className="divide-y-2 divide-bg">
              <p className="px-5 py-3.5 text-ui-body text-ink-2">
                How many more boxes fit on each machine, at full memory use.
                {capacity.data?.some((size) => size.caps?.length) && " gVisor may fit more when boxes use less than their caps."}
              </p>
              {capacity.status === "error" ? (
                <p role="alert" className="px-5 py-3.5 text-ui-body text-err">
                  Box capacity unavailable. {capacity.error}
                </p>
              ) : (
                <DataTable
                  label="Box sizes"
                  bordered={false}
                  className="max-sm:[&_td]:px-2 max-sm:[&_th]:px-2 max-sm:[&_tr>*:first-child]:pl-5"
                  columns={[
                    { header: "Machine" },
                    ...(capacity.data ?? []).map((size) => ({
                      header: (
                        <>
                          <span className="whitespace-nowrap">{size.cpu} vCPU,</span> <span className="whitespace-nowrap">{size.memory}</span>
                        </>
                      ),
                    })),
                  ]}
                  loading={!loaded || !capacity.data}
                  skeletonRows={Math.max(1, workers.length)}
                  skeletonRowHeightClass="h-[1.5em]"
                >
                  {workers.map((w) => (
                    <DataRow key={w.id}>
                      <Cell className="font-mono break-words text-ink">{w.name}</Cell>
                      {(capacity.data ?? []).map((size) => {
                        const count = w.online ? size.fits[w.name] : undefined;
                        return (
                          <Cell key={`${size.cpu}/${size.memory}`} className={`font-mono ${count ? "text-ink" : "text-ink-3"}`}>
                            {count ?? (w.online ? "unknown" : "offline")}
                          </Cell>
                        );
                      })}
                    </DataRow>
                  ))}
                </DataTable>
              )}
              <details className="group px-5 py-3.5 text-ui-body">
                <summary className="flex w-fit cursor-pointer list-none items-center gap-1.5 text-ink-2"><ChevronRight className="h-4 w-4 shrink-0 text-ink-3 transition-transform group-open:rotate-90" />Check a custom box size</summary>
                <form
                  className="mt-2 flex flex-wrap items-end gap-2"
                  onSubmit={(ev) => {
                    ev.preventDefault();
                    const form = new FormData(ev.currentTarget);
                    setCustomSize({ cpu: Number(form.get("cpu")), memMiB: Number(form.get("memory")) });
                  }}
                  onReset={() => setCustomSize(undefined)}
                >
                  <label className="grid gap-1.5 text-ui-meta font-medium text-ink-2">
                    vCPUs
                    <input name="cpu" type="number" min="1" max="64" required className="ui-field w-24 border border-line-2 bg-bg px-2 text-ink" />
                  </label>
                  <label className="grid gap-1.5 text-ui-meta font-medium text-ink-2">
                    Memory (MiB)
                    <input name="memory" type="number" min="1" max="524288" required className="ui-field w-32 border border-line-2 bg-bg px-2 text-ink" />
                  </label>
                  <button type="submit" className="ui-button-secondary px-3.5">Check size</button>
                  {customSize && (
                    <button type="reset" className="ui-button-secondary px-3.5">Clear</button>
                  )}
                </form>
              </details>
            </div>
          </FoldingCard>
        )}
      </div>
      {leadTarget && (
        <MakeLeadModal target={leadTarget} lead={lead} onClose={() => setLeadTarget(null)} onLeadMoved={onLeadMoved} />
      )}
    </div>
  );

  return (
    <div className="w-full">
      <div className="mb-6 flex min-h-11 flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">Machines</h1>
        </div>
        {active === "machines" && (
          <div className="flex items-center gap-3">
            {loaded ? (
              <span className="font-mono text-ui-meta text-ink-3">{workers.length} total</span>
            ) : (
              <SkeletonLine width="48px" className="h-[11px]" />
            )}
            {canLogs && (
              <button
                type="button"
                onClick={() => {
                  if (!upgradeOpen && behindCount > 0 && lead?.version) {
                    setUpgradeVersion(lead.version);
                  }
                  setUpgradeOpen((v) => !v);
                }}
                className="inline-flex ui-button-secondary items-center gap-1.5 px-4"
              >
                Upgrade
              </button>
            )}
            <button
              type="button"
              onClick={onAddMachine}
              className="inline-flex ui-button-primary items-center gap-1.5 px-4"
            >
              <Plus className="h-4 w-4" />
              Add machine
            </button>
          </div>
        )}
      </div>

      {canLogs ? (
        <PageTabs
          label="Machine sections"
          tabs={[
            ["machines", "Machines"],
            [
              "backups",
              <span key="backups" className="inline-flex items-center gap-1.5">
                Backups
                {(bucketFailed || bucketWarns) && (
                  <span className={`h-2 w-2 rounded-full ${bucketFailed ? "bg-err" : "bg-warn-dot"}`}>
                    <span className="sr-only">has a problem</span>
                  </span>
                )}
              </span>,
            ],
            ["tailscale", "Tailscale"],
            [
              "doctor",
              <span key="doctor">
                Doctor
                {failed + warned > 0 && (
                  <span className={failed ? "text-err" : "text-warn"}>
                    {" "}
                    · {failed || warned} <span className="max-sm:sr-only">{failed ? "fail" : "warn"}</span>
                  </span>
                )}
              </span>,
            ],
          ]}
          active={active}
          onChange={onTab}
        >
          <TabSection id="machines">{machines}</TabSection>
          <TabSection id="backups">
            <BucketPanel
              bucket={bucket ?? null}
              loading={bucketLoad.status === "loading"}
              error={bucketLoad.status === "error" ? bucketLoad.error : null}
              onChanged={() => void reloadBucket()}
              onSwitched={putBucket}
              links={{ boxes: boxes.map((b) => b.id), onNavigate, onOpenOperation }}
            />
          </TabSection>
          <TabSection id="tailscale">
            <TailnetPanel onNotify={onNotify} />
          </TabSection>
          <TabSection id="doctor">
            <MachineDoctorPanel load={doctorLoad} onRerun={() => void reloadDoctor()} />
          </TabSection>
        </PageTabs>
      ) : (
        machines
      )}
    </div>
  );
}

const webhookEventHelp: Partial<Record<string, string>> = {
  created: "A box is created",
  asleep: "A box goes to sleep",
  awake: "A box wakes up",
  removed: "A box is deleted",
  failed: "A box fails or crashes",
  attention: "An agent is waiting for you",
  finished: "An agent's task ends",
};

function lastDelivery(h: Webhook): string {
  if (!h.last_at) return "never";
  const at = new Date(h.last_at).toLocaleString();
  return h.last_error ? `failed ${at}: ${h.last_error}` : `${String(h.last_status ?? "")} ${at}`;
}

/** Webhook endpoints: the box events hutchd posts, signed, and how the last one went. */
export function WebhooksPage({ onNotify }: { onNotify: (msg: string) => void }) {
  const [load, reload] = useLoad(() => api.listWebhooks(), [], "Failed to load webhooks");
  const hooks = load.data ?? [];
  const [url, setUrl] = useState("");
  const [events, setEvents] = useState<string[]>([]);
  const [secret, setSecret] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);

  const act = async (id: string, what: () => Promise<string>) => {
    setBusy(id);
    try {
      onNotify(await what());
      void reload();
    } catch (err) {
      onNotify(errText(err, "Webhook request failed"));
    } finally {
      setBusy(null);
    }
  };
  const add = () =>
    act("add", async () => {
      const res = await api.addWebhook({ url: url.trim(), events });
      setSecret(res.secret);
      setUrl("");
      setEvents([]);
      return `Added webhook ${res.webhook.id}`;
    });
  const test = (h: Webhook) =>
    act(h.id, async () => {
      const res = await api.testWebhook(h.id);
      return res.last_error ? `Test failed: ${res.last_error}` : `Test delivered (${String(res.last_status ?? "")})`;
    });
  const remove = (h: Webhook) => {
    if (!window.confirm(`Remove the webhook to ${h.url}?`)) return;
    void act(h.id, async () => {
      await api.deleteWebhook(h.id);
      return `Removed webhook ${h.id}`;
    });
  };

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <h1 className="text-ui-title font-medium tracking-[-0.01em]">Webhooks</h1>
      </div>

      <div className="rounded-[2px] bg-surface p-4">
        <div className="flex flex-wrap gap-2">
          <input
            type="url"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            placeholder="https://example.com/hutch"
            aria-label="Webhook URL"
            className="ui-input min-w-[240px] flex-1"
          />
          <button
            type="button"
            disabled={!url.trim() || busy === "add"}
            onClick={() => void add()}
            className="inline-flex ui-button-primary items-center gap-1.5 px-4 disabled:opacity-50"
          >
            <Plus className="h-4 w-4" />
            Add webhook
          </button>
        </div>
        <div className="mt-4 text-ui-meta font-medium text-ink-3">Events</div>
        <div className="mt-2 grid grid-cols-1 gap-px overflow-hidden rounded-[2px] border border-line bg-line sm:grid-cols-2 lg:grid-cols-4">
          <label
            className={`flex cursor-pointer items-start gap-2.5 px-3.5 py-3 transition-colors ${
              events.length === 0 ? "bg-accent-bg" : "bg-surface hover:bg-surface-2"
            }`}
          >
            <input
              type="checkbox"
              checked={events.length === 0}
              onChange={() => setEvents([])}
              className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer accent-accent"
            />
            <span className="min-w-0">
              <span className="block font-mono text-ui-body font-medium text-ink">all</span>
              <span className="mt-0.5 block text-ui-meta leading-snug text-ink-3">Every box event</span>
            </span>
          </label>
          {WEBHOOK_EVENTS.map((ev) => {
            const checked = events.includes(ev);
            return (
              <label
                key={ev}
                className={`flex cursor-pointer items-start gap-2.5 px-3.5 py-3 transition-colors ${
                  checked ? "bg-accent-bg" : "bg-surface hover:bg-surface-2"
                }`}
              >
                <input
                  type="checkbox"
                  checked={checked}
                  onChange={(e) => setEvents(e.target.checked ? [...events, ev] : events.filter((x) => x !== ev))}
                  className="mt-0.5 h-4 w-4 shrink-0 cursor-pointer accent-accent"
                />
                <span className="min-w-0">
                  <span className="block font-mono text-ui-body font-medium text-ink">{ev}</span>
                  <span className="mt-0.5 block text-ui-meta leading-snug text-ink-3">{webhookEventHelp[ev]}</span>
                </span>
              </label>
            );
          })}
        </div>
        {secret && (
          <ModalFrame title="Webhook secret" footerHint="POST /v1/webhooks" dismissable={false} onClose={() => setSecret(null)}>
            <div className="space-y-4">
              <div className="rounded-[2px] bg-bg p-3.5 text-ui-meta text-ink-2">
                Copy this secret now. It signs each delivery, and Hutch can't show it again.
              </div>
              <div className="flex items-center gap-2 rounded-[2px] border border-line-2 bg-bg p-2.5">
                <code className="min-w-0 flex-1 break-all font-mono text-ui-meta text-ink">{secret}</code>
                <button
                  type="button"
                  onClick={() => void copyText(secret).then(() => onNotify("Copied webhook secret"))}
                  className="inline-flex ui-button-secondary shrink-0 items-center gap-1 px-4"
                >
                  <Copy className="h-4 w-4" />
                  Copy
                </button>
              </div>
              <div className="flex justify-end">
                <button
                  type="button"
                  onClick={() => setSecret(null)}
                  className="ui-button-primary px-4"
                >
                  Done
                </button>
              </div>
            </div>
          </ModalFrame>
        )}
      </div>

      <DataTable
        label="Webhooks"
        columns={[
          { header: "URL" },
          { header: "Events" },
          { header: "Last delivery" },
          { header: "", right: true },
        ]}
        className="mt-4"
        loading={load.status === "loading" && !load.data}
        skeletonRows={2}
        empty={hooks.length === 0 ? (load.status === "error" ? load.error : "No webhooks yet.") : null}
      >
        {hooks.map((h) => (
          <DataRow key={h.id}>
            <Cell>
              <div className="break-all font-mono text-ui-body text-ink">{h.url}</div>
              <div className="font-mono text-ui-caption text-ink-3">{h.id}</div>
            </Cell>
            <Cell className="font-mono text-ui-meta text-ink-2">{h.events.length > 0 ? h.events.join(", ") : "all"}</Cell>
            <Cell className={`text-ui-meta ${h.last_error ? "text-err" : "text-ink-2"}`}>{lastDelivery(h)}</Cell>
            <Cell className="whitespace-nowrap text-right">
              <button
                type="button"
                disabled={busy === h.id}
                onClick={() => void test(h)}
                className="mr-2 ui-button-secondary px-4 disabled:opacity-50"
              >
                Test
              </button>
              <button
                type="button"
                disabled={busy === h.id}
                onClick={() => remove(h)}
                className="ui-button border border-line-2 bg-bg px-4 text-err hover:border-err-line hover:bg-err-bg disabled:opacity-50"
              >
                Remove
              </button>
            </Cell>
          </DataRow>
        ))}
      </DataTable>
      <p className="mt-3 font-mono text-ui-meta text-ink-3">
        Each box event is posted as a <span className="text-ink-2">hutch events --json</span> line, signed with the endpoint&apos;s
        secret in <span className="text-ink-2">Hutch-Signature</span>; failed deliveries retry for about 7 minutes.
      </p>
    </div>
  );
}

export function AgentsPage({
  onNotify,
  onTabChange,
  tab = "providers",
}: {
  onNotify: (msg: string) => void;
  onTabChange?: (tab: AgentsTab) => void;
  tab?: "providers" | "github";
}) {
  // The credential profile the page configures; "" until the list loads, then
  // the default profile.
  const [profile, setProfile] = useState("");
  const [addingProvider, setAddingProvider] = useState<null | "llm" | "http">(null);
  // The OAuth wizard: open with an adapter preselected, or "" for the default.
  const [loggingIn, setLoggingIn] = useState<string | null>(null);
  const [profilesState, loadProfiles] = useLoad(
    async () => {
      const [list, github] = await Promise.all([api.listProfiles(), api.listGitHubAccounts()]);
      return { ...list, accounts: github.accounts };
    },
    [],
    "Failed to load credential profiles and GitHub accounts",
  );
  const profiles = profilesState.data?.profiles ?? [];
  useEffect(() => {
    const data = profilesState.data;
    if (!data) return;
    setProfile((cur) => (cur && data.profiles.some((p) => p.name === cur) ? cur : data.default));
  }, [profilesState.data]);
  const reloadProfiles = async (select?: string) => {
    await loadProfiles();
    if (select) setProfile(select);
  };
  // Loaded apart from the page: listing models can take a while, and only the
  // default-model menus need them. null while loading; empty when it fails.
  const [modelLists, setModelLists] = useState<ProfileModels["models"]>(null);
  // The page loads in one wave: with no profile chosen yet it asks for the
  // default profile's, alongside the profile list. When that list then names
  // the same profile, the one answer stands; every later load asks again.
  const page = useRef<{ arg: string; profile: string; providers: Provider[]; agents: AgentInfo[] } | null>(null);
  const models = useRef<{ arg: string; profile: string } | null>(null);
  useEffect(() => {
    const m = models.current;
    if (m && profile && m.arg === "" && m.profile === profile) {
      models.current = { arg: profile, profile };
      return;
    }
    let live = true;
    setModelLists(null);
    api.listModels(profile || undefined).then(
      (res) => {
        if (!live) return;
        models.current = { arg: profile, profile: profile || (page.current?.profile ?? "") };
        setModelLists(res);
      },
      () => live && setModelLists({ providers: [], lists: [] }),
    );
    return () => {
      live = false;
    };
  }, [profile]);
  // Each part fails alone (to empty), so the page always loads.
  const [state, load] = useLoad(
    async () => {
      const prev = page.current;
      if (prev && profile && prev.arg === "" && prev.profile === profile) {
        page.current = { ...prev, arg: profile };
        return page.current;
      }
      const [providerRes, agentList] = await Promise.all([
        api.listProviders(profile), api.listAgents(profile || undefined),
      ]);
      page.current = { arg: profile, profile: providerRes.profile, providers: providerRes.providers, agents: agentList };
      if (models.current && models.current.arg === "" && !models.current.profile) models.current.profile = providerRes.profile;
      return page.current;
    },
    [profile],
    "Failed to load logins",
  );
  // Only the first load shows skeletons; a refresh after a change keeps the page.
  const loading = state.status === "loading" && !state.data;
  const { providers = [], agents = [] } = state.data ?? {};
  // The profile the page shows: the chosen one, or the default it loaded.
  const shown = profile || state.data?.profile || "";
  // A load after a change always asks again; the one-wave shortcut is for the
  // profile settling at page load only.
  const reload = () => { page.current = null; return load(); };
  const refreshAgents = async () => {
    await reload();
    api.listModels(shown).then(res => setModelLists(res), () => setModelLists({ providers: [], lists: [] }));
  };

  const setDefaultAgent = async (name: string) => {
    try {
      await api.updateProfile(shown, { default_agent: name });
      onNotify(`${name} is now ${shown}'s default agent`);
      await reload();
    } catch (err) {
      onNotify(errText(err, "Failed to set the default agent"));
    }
  };
  const setDefaultModel = async (name: string, model: string) => {
    try {
      // A saved effort the new model doesn't take would refuse every start.
      const saved = agents.find((a) => a.name === name)?.default_effort;
      const levels = modelEfforts({ agents, providers, models: modelLists }, name, "", model);
      const drop = saved && levels.length > 0 && !levels.includes(saved);
      await api.updateProfile(shown, { models: { [name]: model }, ...(drop ? { reasoning_efforts: { [name]: "" } } : {}) });
      onNotify(model ? `${name} now runs ${model} by default in ${shown}` : `${name} runs its own default model in ${shown}`);
      await reload();
    } catch (err) {
      onNotify(errText(err, "Failed to set the default model"));
    }
  };
  const setDefaultEffort = async (name: string, effort: string) => {
    try {
      await api.updateProfile(shown, { reasoning_efforts: { [name]: effort } });
      onNotify(effort ? `${name} now thinks at ${effort} by default in ${shown}` : `${name} runs at its own default effort in ${shown}`);
      await reload();
    } catch (err) {
      onNotify(errText(err, "Failed to set the default effort"));
    }
  };


  return (
    <div className="w-full space-y-6">
      {addingProvider && (
        <SealAuthModal
          profile={shown}
          initialProtocol={addingProvider === "http" ? "http" : "openai"}
          onClose={() => setAddingProvider(null)}
          onSealed={(entry) => {
            setAddingProvider(null);
            onNotify(`Added ${entry.name} to ${shown}`);
            void refreshAgents();
          }}
        />
      )}
      {loggingIn !== null && (
        <OAuthLoginModal
          initialAdapter={loggingIn || undefined}
          profile={shown}
          onClose={() => setLoggingIn(null)}
          onDone={(entry) => {
            setLoggingIn(null);
            onNotify(`Logged in ${entry.name} in ${shown}`);
            void refreshAgents();
          }}
        />
      )}
      <div className="flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">Agents</h1>
        </div>
      </div>

      {onTabChange && <AgentsTabs active={tab} onChange={onTabChange} />}

      {tab === "providers" && (loading || (profilesState.status === "loading" && !profilesState.data)) && <ProvidersSkeleton />}

      {tab === "providers" && !loading && !(profilesState.status === "loading" && !profilesState.data) && <>
      {profile && profiles.length > 0 && (
        <ProfileBar
          profiles={profiles}
          selected={profile}
          onSelect={setProfile}
          onChanged={reloadProfiles}
          onNotify={onNotify}
        />
      )}
      {profilesState.status === "error" && (
        <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body text-err">
          {profilesState.error}
        </div>
      )}

      {state.status === "error" && <div className="text-err">{state.error}</div>}
      <AgentsAuthCards
        agents={agents} providers={providers} profile={shown} modelLists={modelLists}
        onLogin={setLoggingIn} onAddProvider={() => setAddingProvider("llm")} onAddHTTPAPI={() => setAddingProvider("http")}
        onChanged={refreshAgents} onNotify={onNotify}
        onSetDefaultAgent={setDefaultAgent} onSetDefaultModel={setDefaultModel} onSetDefaultEffort={setDefaultEffort}
      />
      <MCPServersCards profile={shown} />
      </>}

      {tab === "github" && !profilesState.data && profilesState.status === "loading" && <GitHubSkeleton />}

      {tab === "github" && profilesState.data && (
        <GitHubAccounts
          accounts={profilesState.data.accounts}
          onChanged={reloadProfiles}
          onNotify={onNotify}
        />
      )}
    </div>
  );
}

function BoxIdentityPanel({
  identity,
  initialUserConfig,
  loading,
  onUserConfigUpdated,
  onNotify,
}: {
  identity: PublicIdentity | null;
  initialUserConfig: ConfigDoc | null;
  loading: boolean;
  onUserConfigUpdated?: ((updated: ConfigDoc) => void) | undefined;
  onNotify: (msg: string) => void;
}) {
  const [userConfig, setUserConfig] = useState<ConfigDoc | null>(initialUserConfig);
  const [hostInput, setHostInput] = useState("");
  const [savingHost, setSavingHost] = useState(false);
  const [hostError, setHostError] = useState<string | null>(null);

  useEffect(() => {
    setUserConfig(initialUserConfig);
  }, [initialUserConfig]);

  const identityJSON = identity ? JSON.stringify(identity, null, 2) : "";
  const hosts = userConfig ? parseIdentityHosts(userConfig.content) : [];

  const updateHosts = async (nextHosts: string[], successMessage: string) => {
    setSavingHost(true);
    setHostError(null);
    try {
      const latest = userConfig ?? (await api.getConfig()).user;
      const nextContent = setIdentityHosts(latest.content, nextHosts);
      const updated = await api.putConfig("user", nextContent, latest.version);
      setUserConfig(updated);
      onUserConfigUpdated?.(updated);
      onNotify(successMessage);
      return true;
    } catch (err) {
      setHostError(errText(err, "Failed to update identity hosts"));
      return false;
    } finally {
      setSavingHost(false);
    }
  };

  const handleAddHost = async (e: SyntheticEvent<HTMLFormElement>) => {
    e.preventDefault();
    const { host, error } = normalizeIdentityHost(hostInput);
    if (error || !host) {
      setHostError(error ?? "Invalid host");
      return;
    }
    if (hosts.some((h) => h.toLowerCase() === host)) {
      setHostError(`${host} is already in keys.identity_hosts`);
      return;
    }
    if (await updateHosts([...hosts, host], `Added identity host ${host}`)) {
      setHostInput("");
    }
  };

  const handleRemoveHost = async (host: string) => {
    const next = hosts.filter((h) => h !== host);
    await updateHosts(next, `Removed identity host ${host}`);
  };

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div>
          <span className="text-ui-section font-medium">Box identity</span>
          <p className="mt-0.5 text-ui-meta text-ink-2">
            Signed <code>X-Hutch-Identity</code> JWTs attached by the proxy for listed HTTPS hosts.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <a
            href="https://github.com/mouizahmed/hutch/tree/main/examples/identity"
            target="_blank"
            rel="noreferrer"
            className="inline-flex ui-button-secondary items-center px-3"
          >
            Verifier example
          </a>
          <button
            type="button"
            disabled={!identity}
            onClick={() =>
              void copyText(identityJSON).then(
                () => onNotify("Copied box identity keys"),
                (err: unknown) => onNotify(errText(err, "Failed to copy box identity keys")),
              )
            }
            className="inline-flex ui-button-secondary items-center gap-1.5 px-3 disabled:opacity-45"
          >
            <Copy className="h-4 w-4" />
            Copy keys
          </button>
        </div>
      </div>

      <div className="space-y-6 p-5">
        <div className="space-y-3">
          <div className="text-ui-meta font-medium text-ink-3">
            Identity hosts (<code>keys.identity_hosts</code>)
          </div>
          <form onSubmit={(e) => void handleAddHost(e)} className="flex gap-2">
            <input
              type="text"
              value={hostInput}
              onChange={(e) => {
                setHostInput(e.target.value);
                if (hostError) setHostError(null);
              }}
              placeholder="service.example.com"
              aria-label="Identity host"
              disabled={savingHost}
              className="ui-input min-w-0 flex-1"
            />
            <button
              type="submit"
              disabled={savingHost}
              className="inline-flex ui-button-secondary shrink-0 items-center gap-1.5 px-3 disabled:opacity-45"
            >
              <Plus className="h-4 w-4" />
              {savingHost ? "Saving..." : "Add host"}
            </button>
          </form>
          {hostError && <p className="text-ui-meta text-err">{hostError}</p>}

          <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
            {hosts.length === 0 && loading && !userConfig ? (
              <SkeletonList rows={2} />
            ) : hosts.length === 0 ? (
              <div className="px-4 py-5 text-center text-ui-body text-ink-3">No identity hosts configured.</div>
            ) : (
              hosts.map((host) => (
                <div key={host} className="flex items-center justify-between gap-3 px-4 py-2.5 transition-colors hover:bg-surface-2">
                  <span className="truncate font-mono text-ui-body text-ink">{host}</span>
                  <button
                    type="button"
                    disabled={savingHost}
                    onClick={() => void handleRemoveHost(host)}
                    aria-label={`Remove ${host}`}
                    className="inline-flex ui-button shrink-0 items-center gap-1.5 border border-line-2 bg-bg px-3.5 text-err hover:border-err-line hover:bg-err-bg disabled:opacity-45"
                  >
                    <Trash2 className="h-4 w-4" />
                    Remove
                  </button>
                </div>
              ))
            )}
          </div>
        </div>

        <div className="space-y-3">
          <div className="text-ui-meta font-medium text-ink-3">Issuer</div>
          {identity ? (
            <>
              <code className="block rounded-[2px] bg-surface-2 px-3 py-2 font-mono text-ui-meta break-all text-ink">{identity.issuer}</code>
              <details className="group text-ui-body">
                <summary className="flex w-fit cursor-pointer list-none items-center gap-1.5 text-ink-2">
                  <ChevronRight className="h-4 w-4 shrink-0 text-ink-3 transition-transform group-open:rotate-90" />
                  Public keys (JWKS)
                </summary>
                <pre className="mt-2 overflow-auto rounded-[2px] bg-surface-2 p-3 font-mono text-ui-meta leading-relaxed text-ink-2">{identityJSON}</pre>
              </details>
            </>
          ) : loading ? (
            <SkeletonText lines={1} label="Loading the issuer" className="rounded-[2px] bg-surface-2 px-3 py-2" />
          ) : (
            <p className="text-ui-body text-ink-3">Box identity keys unavailable.</p>
          )}
        </div>
      </div>
    </div>
  );
}

export function EventsPage({
  events,
  live,
  paused,
  onTogglePause,
}: {
  events: EventRow[];
  live: boolean;
  paused: boolean;
  onTogglePause: () => void;
}) {
  const [filter, setFilter] = useState("");
  const filtered = events.filter(
    (e) =>
      !filter.trim() ||
      e.type.includes(filter.toLowerCase()) ||
      e.subject.toLowerCase().includes(filter.toLowerCase()) ||
      e.detail.toLowerCase().includes(filter.toLowerCase()),
  );

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">Events</h1>
          <p className="mt-1 flex items-center gap-2 text-ui-body text-ink-2">
            {live ? <span className="h-2 w-2 rounded-full bg-ok-dot" /> : <Spinner className="text-warn" />}
            {live ? "Streaming /v1/events via SSE" : "Reconnecting to /v1/events"}
          </p>
        </div>
        <div className="flex items-center gap-2">
          <input
            type="text"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            placeholder="Filter events..."
            className="ui-input w-48"
          />
          <button
            type="button"
            onClick={onTogglePause}
            className="inline-flex ui-button-secondary items-center gap-1.5 px-4"
          >
            {paused ? <Play className="h-4 w-4" /> : <Pause className="h-4 w-4" />}
            {paused ? "Resume" : "Pause"}
          </button>
        </div>
      </div>

      <DataTable
        label="Events"
        columns={[
          { header: "Time" },
          { header: "Type" },
          { header: "Subject" },
          { header: "Detail" },
        ]}
        empty={filtered.length === 0 ? "Waiting for fleet events..." : null}
      >
        {filtered.map((ev, i) => (
          <DataRow key={i}>
            <Cell className="font-mono text-ui-meta text-ink-3">{ev.ts}</Cell>
            <Cell>
              <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-ui-caption text-ink-2">
                {ev.type}
              </span>
            </Cell>
            <Cell className="font-mono text-ui-meta text-ink">{ev.subject}</Cell>
            <Cell className="text-ui-meta text-ink-2">{ev.detail}</Cell>
          </DataRow>
        ))}
      </DataTable>
    </div>
  );
}

type ConfigTarget = { kind: "machine" } | { kind: "user" } | { kind: "on"; machine: string };

const CONFIG_TABS = [
  ["settings", "Settings"],
  ["toml", "Edit as TOML"],
  ["identity", "Box identity"],
] as const;

export function ConfigPage({
  onNotify,
  onOpenEnvironment,
}: {
  onNotify: (msg: string) => void;
  /** An environment's setup, or with no id the list of them. */
  onOpenEnvironment: (id: string) => void;
}) {
  const [configs, setConfigs] = useState<Configs | null>(null);
  const [identity, setIdentity] = useState<PublicIdentity | null>(null);
  const [workers, setWorkers] = useState<Worker[]>([]);
  const [environments, setEnvironments] = useState<Environment[]>([]);
  const [startedOverrides, setStartedOverrides] = useState<string[]>([]);
  const [tab, setTab] = useState<(typeof CONFIG_TABS)[number][0]>("settings");
  const [target, setTarget] = useState<ConfigTarget>({ kind: "machine" });
  const [draft, setDraft] = useState("");
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [valErrors, setValErrors] = useState<Array<{ line: number; message: string }>>([]);
  const [valOk, setValOk] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const readDoc = (c: Configs, t: ConfigTarget) => {
    if (t.kind === "user") return c.user;
    if (t.kind === "on") return c.on?.[t.machine];
    return c.machine;
  };

  // Load raw config docs, live machines, registered environments, and box identity keys together.
  const [loaded] = useLoad(
    async () => {
      const [data, workerList, environmentList, idInfo] = await Promise.all([
        api.getConfig(),
        api.listWorkers().catch(() => [] as Worker[]),
        api.listEnvironments().catch(() => [] as Environment[]),
        api.keysIdentity().catch(() => null),
      ]);
      setConfigs(data);
      setIdentity(idInfo);
      setWorkers(workerList);
      setEnvironments(environmentList);
      setDraft(readDoc(data, target)?.content ?? "");
      setDirty(false);
      setValErrors([]);
      setValOk(false);
      return data;
    },
    [],
    "Failed to load configuration",
  );
  const loading = loaded.status === "loading";
  const shownError = error ?? (loaded.status === "error" ? loaded.error : null);

  const switchTarget = (next: ConfigTarget, initialContent?: string) => {
    setTarget(next);
    setError(null);
    setValErrors([]);
    setValOk(false);
    setDraft(initialContent ?? (configs ? readDoc(configs, next)?.content ?? "" : ""));
    setDirty(false);
  };

  /** The page's copy of a document a save returned. */
  const keepDoc = (saved: ConfigTarget, updated: ConfigDoc) =>
    setConfigs((prev) => {
      if (!prev) return prev;
      if (saved.kind === "user") return { ...prev, user: updated };
      if (saved.kind === "on") return { ...prev, on: { ...(prev.on ?? {}), [saved.machine]: updated } };
      return { ...prev, machine: updated };
    });

  const startMachineOverride = (machineName: string) => {
    if (!machineName) return;
    setStartedOverrides((prev) => (prev.includes(machineName) ? prev : [...prev, machineName]));
    const existing = configs?.on?.[machineName]?.content ?? "";
    switchTarget({ kind: "on", machine: machineName }, existing || "version = 1\n");
  };

  const handleValidate = async () => {
    setError(null);
    const name = target.kind === "user" ? "user" : "machine";
    const on = target.kind === "on" ? target.machine : undefined;
    try {
      const res = await api.validateConfig(name, draft, on);
      setValOk(res.ok);
      setValErrors(res.errors);
    } catch (err) {
      setError(errText(err, "Validation failed"));
    }
  };

  const handleSave = async () => {
    setSaving(true);
    setError(null);
    const name = target.kind === "user" ? "user" : "machine";
    const on = target.kind === "on" ? target.machine : undefined;
    const baseVersion = configs ? readDoc(configs, target)?.version ?? 0 : 0;
    try {
      const updated = await api.putConfig(name, draft, baseVersion, on);
      keepDoc(target, updated);
      setDirty(false);
      setValOk(true);
      setValErrors([]);
      onNotify("Configuration validated and saved");
    } catch (err) {
      setError(errText(err, "Failed to save configuration"));
    } finally {
      setSaving(false);
    }
  };

  const { withOverride, withoutOverride, allMachines } = partitionMachineOverrides(
    workers,
    configs?.on,
    startedOverrides,
  );
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <div>
          <h1 className="text-ui-title font-medium tracking-[-0.01em]">Config</h1>
        </div>
        {tab === "toml" && (
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => void handleValidate()}
              className="ui-button-secondary px-4"
            >
              Validate
            </button>
            <button
              type="button"
              disabled={!dirty || saving}
              onClick={() => void handleSave()}
              className="inline-flex ui-button-primary items-center gap-1.5 px-4 disabled:opacity-40"
            >
              <Check className="h-4 w-4" />
              {saving ? "Saving..." : "Save"}
            </button>
          </div>
        )}
      </div>

      <div className="mb-4">
        <PageTabs
          label="Config sections"
          tabs={CONFIG_TABS}
          active={tab}
          onChange={(next) => {
            // An unsaved draft is dropped: a setting saved meanwhile would be written over.
            switchTarget(target);
            setTab(next);
          }}
        />
      </div>

      {tab === "toml" && (
      <div className="mb-4 flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          onClick={() => switchTarget({ kind: "machine" })}
          className={`h-11 rounded-[2px] border px-4 font-mono text-ui-body ${
            target.kind === "machine"
              ? "border-accent-line bg-accent-bg text-ink"
              : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
          }`}
        >
          machine (hutch.toml)
        </button>
        <button
          type="button"
          onClick={() => switchTarget({ kind: "user" })}
          className={`h-11 rounded-[2px] border px-4 font-mono text-ui-body ${
            target.kind === "user"
              ? "border-accent-line bg-accent-bg text-ink"
              : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
          }`}
        >
          user (user.toml)
        </button>
        {withOverride.map((m) => (
          <button
            key={m}
            type="button"
            onClick={() => switchTarget({ kind: "on", machine: m })}
            className={`h-11 rounded-[2px] border px-4 font-mono text-ui-body ${
              target.kind === "on" && target.machine === m
                ? "border-accent-line bg-accent-bg text-ink"
                : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
            }`}
          >
            machine · {m}
          </button>
        ))}
        {withoutOverride.length > 0 && (
          <MenuTrigger>
            <AriaButton className="ui-button cursor-pointer border border-dashed border-line-2 bg-bg px-3 font-mono text-ink-2 outline-none hover:border-line-strong hover:bg-surface-2 hover:text-ink data-focus-visible:border-accent-line aria-expanded:border-line-strong aria-expanded:text-ink">
              + Add machine override
            </AriaButton>
            <Popover placement="bottom start" offset={4} className="min-w-(--trigger-width) border border-line-2 bg-bg text-ink shadow-lg outline-none">
              <Menu
                aria-label="Add machine override"
                onAction={(key) => startMachineOverride(String(key))}
                className="max-h-[320px] overflow-y-auto py-1.5 outline-none"
              >
                {withoutOverride.map((m) => (
                  <MenuItem
                    key={m}
                    id={m}
                    className="cursor-pointer px-3 py-2 font-mono text-ui-body text-ink-2 outline-none select-none data-focused:bg-surface-2 data-focused:text-ink data-hovered:bg-surface-2 data-hovered:text-ink"
                  >
                    {m}
                  </MenuItem>
                ))}
              </Menu>
            </Popover>
          </MenuTrigger>
        )}
      </div>
      )}

      {shownError && (
        <div className="mb-3 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-meta text-err">
          {shownError}
        </div>
      )}

      {tab === "identity" ? (
        <BoxIdentityPanel
          identity={identity}
          initialUserConfig={configs?.user ?? null}
          loading={loading}
          onUserConfigUpdated={(updated) => keepDoc({ kind: "user" }, updated)}
          onNotify={onNotify}
        />
      ) : tab === "settings" ? (
        <SettingsTab
          environments={environments}
          machines={allMachines}
          onSaved={({ layer, on }, updated) => keepDoc(on ? { kind: "on", machine: on } : { kind: layer }, updated)}
          onOpenEnvironment={onOpenEnvironment}
        />
      ) : (
        <>
          {valErrors.length > 0 && (
            <div className="mb-3 space-y-1 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 font-mono text-ui-meta text-err">
              {valErrors.map((e, i) => (
                <div key={i}>
                  line {e.line}: {e.message}
                </div>
              ))}
            </div>
          )}
          {valOk && valErrors.length === 0 && (
            <div className="mb-3 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2 text-ui-meta text-ok">
              Valid TOML and schema.
            </div>
          )}

          <div className="relative overflow-hidden rounded-[2px] bg-surface">
            {loading && !draft && <SkeletonText lines={8} className="pointer-events-none absolute inset-x-4 top-4 font-mono" />}
            <textarea
              value={draft}
              onChange={(e) => {
                setDraft(e.target.value);
                setDirty(true);
                setValOk(false);
              }}
              spellCheck={false}
              placeholder={
                loading
                  ? ""
                  : target.kind === "on"
                    ? `# Per-machine overrides for ${target.machine} (machine.*, api.listen, api.preview_listen, api.hosts)`
                    : "# Hutch TOML config"
              }
              className="min-h-[420px] w-full resize-y bg-surface p-4 font-mono text-ui-meta leading-6 text-ink placeholder-ink-3"
            />
          </div>
        </>
      )}
    </div>
  );
}
