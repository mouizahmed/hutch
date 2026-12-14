import { useEffect, useRef, useState, type SyntheticEvent } from "react";
import { removalOf, SealAuthModal } from "./AuthForms";
import { OAuthLoginModal } from "./OAuthWizard";
import { MakeLeadModal } from "./Modals";
import { PushDevices } from "./PushDevices";
import { TailnetPanel } from "./TailnetPanel";
import {
  AgentIcon,
  PixelCheck as Check,
  PixelCopy as Copy,
  PixelPause as Pause,
  PixelPlay as Play,
  PixelKey as KeyRound,
  PixelPlus as Plus,
  PixelRefresh as RefreshCw,
  PixelShield as ShieldCheck,
  PixelTrash as Trash2,
  PixelWarning as Warning,
} from "./PixelIcons";
import {
  api,
  type AgentInfo,
  type APIToken,
  type AuthEntry,
  type Box,
  type BucketInfo,
  type ConfigDoc,
  type ConfigExplainResult,
  type Configs,
  type DoctorCheck,
  type DoctorResult,
  type GCResult,
  type NotifyTestResult,
  type Project,
  type PublicIdentity,
  type Snapshot,
  type Webhook,
  type Worker,
  type WorkerMetricSample,
  WEBHOOK_EVENTS,
  errText,
} from "../lib/api";
import { copyText } from "../lib/clipboard";
import { useLoad, type Load } from "../lib/hooks";
import { isBehindLead } from "../lib/fleet";
import {
  filterEffectiveSettings,
  formatWithheldValue,
  isMachineOverrideSetting,
  partitionMachineOverrides,
  settingLayerLabel,
  type EffectiveLayerFilter,
} from "../lib/configEffective";
import { normalizeIdentityHost, parseIdentityHosts, setIdentityHosts } from "../lib/identityConfig";
import { appendWorkerSample, diskUsedPercent, sparklinePoints, trimMetricWindow } from "../lib/machineMetrics";
import { SkeletonLine, SkeletonList, SkeletonRows, SkeletonText, Spinner } from "./Loading";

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
  const button = "inline-flex h-11 items-center gap-1.5 rounded-[2px] border px-4 text-[13px] disabled:opacity-60";

  return (
    <div className="flex flex-wrap items-center justify-between gap-3 border-t border-line px-5 py-3">
      <div>
        <div className="text-[13px] font-medium text-ink">Garbage collection</div>
        <div role="status" className="text-[12.5px] text-ink-2">
          {report && (
            <>
              {report.dryRun ? "Would delete" : "Deleted"}{" "}
              {report.result.pruned} snapshot {report.result.pruned === 1 ? "manifest" : "manifests"} and{" "}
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
        {error && <div role="alert" className="text-[12.5px] text-err">{error}</div>}
      </div>
      <div className="flex flex-wrap gap-2">
        {preview ? (
          <>
            <button type="button" className={`${button} border-line-2 hover:bg-surface-2`} onClick={() => setReport(null)}>
              Cancel
            </button>
            <button type="button" className={`${button} border-err-line bg-err-bg text-err`} onClick={() => void collect(false)}>
              Confirm deletion
            </button>
          </>
        ) : (
          <button type="button" className={`${button} border-line-2 hover:bg-surface-2`} disabled={busy !== null} onClick={() => void collect(true)}>
            Preview cleanup
          </button>
        )}
      </div>
    </div>
  );
}

function BucketPanel({
  bucket,
  loading,
  error,
  onNotify,
  onCollected,
}: {
  bucket: BucketInfo | null;
  loading: boolean;
  error: string | null;
  onNotify: (msg: string) => void;
  onCollected: () => void;
}) {
  const copySetup = () =>
    void copyText("hutch machine bucket").then(
      () => onNotify("Copied hutch machine bucket"),
      (err: unknown) => onNotify(errText(err, "Failed to copy command")),
    );

  if (loading && !bucket) {
    return (
      <div role="status" aria-label="Loading backup bucket" className="mb-6 rounded-[2px] border border-line bg-surface">
        <div className="flex items-center justify-between gap-3 border-b border-line px-5 py-3.5">
          <div className="flex items-center gap-2.5">
            <span className="skeleton h-2 w-2 rounded-full" aria-hidden />
            <SkeletonLine width="96px" className="h-[13px]" />
            <SkeletonLine width="120px" className="h-[13px] opacity-60" />
          </div>
          <SkeletonLine width="140px" className="h-[11px] opacity-50" />
        </div>
        <div className="grid grid-cols-2 gap-5 p-5 sm:grid-cols-3 lg:grid-cols-5">
          {[0, 1, 2, 3, 4].map((i) => (
            <div key={i} className="space-y-2">
              <SkeletonLine width="56%" className="h-[11px] opacity-60" />
              <SkeletonLine width="78%" className="h-[13px]" />
            </div>
          ))}
        </div>
        <div className="flex items-center justify-between gap-3 border-t border-line px-5 py-3">
          <SkeletonLine width="140px" className="h-[13px]" />
          <SkeletonLine width="124px" className="h-11" />
        </div>
      </div>
    );
  }
  if (error) {
    return (
      <div className="mb-6 rounded-[2px] border border-err-line bg-err-bg px-5 py-4 text-[12.5px] text-err">
        {error}
      </div>
    );
  }
  if (!bucket) return null;

  if (!bucket.configured) {
    return (
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4 rounded-[2px] border border-warn bg-surface-2 px-5 py-4">
        <div className="flex items-start gap-3">
          <Warning className="mt-0.5 h-4 w-4 shrink-0 text-warn" />
          <div>
            <div className="text-[13.5px] font-medium text-ink">No backup bucket configured</div>
            <p className="mt-1 text-[12.5px] text-ink-2">
              Losing this machine loses its boxes and templates. Set up a bucket from the CLI:{" "}
              <code className="font-mono text-ink">hutch machine bucket</code>
            </p>
          </div>
        </div>
        <button
          type="button"
          onClick={copySetup}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 bg-bg px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
        >
          <Copy className="h-3.5 w-3.5" />
          Copy command
        </button>
      </div>
    );
  }

  const dotClass = !bucket.healthy ? "bg-err" : bucket.warning ? "bg-warn-dot" : "bg-ok-dot";
  const versioningLabel = bucket.versioning || "unknown";

  return (
    <div className="mb-6 rounded-[2px] border border-line bg-surface">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
        <div className="flex items-center gap-2.5">
          <span className={`h-2 w-2 rounded-full ${dotClass}`} />
          <span className="text-[13px] font-medium text-ink">Backup bucket</span>
          <span className="font-mono text-[12.5px] font-semibold text-ink">{bucket.name}</span>
        </div>
        <span className="font-mono text-[11.5px] text-ink-3">
          CLI: hutch machine bucket
        </span>
      </div>
      <div className="grid grid-cols-2 gap-5 p-5 sm:grid-cols-3 lg:grid-cols-5">
        <div>
          <div className="text-[11.5px] text-ink-3">Provider</div>
          <div className="mt-1 text-[13px] text-ink">{bucket.provider || "S3-compatible"}</div>
          {(bucket.endpoint || bucket.region) && (
            <div className="mt-0.5 truncate font-mono text-[11.5px] text-ink-3" title={bucket.endpoint || bucket.region}>
              {[bucket.region, bucket.endpoint].filter(Boolean).join(" · ")}
            </div>
          )}
        </div>
        <div>
          <div className="text-[11.5px] text-ink-3">Bucket</div>
          <div className="mt-1 font-mono text-[13px] text-ink">{bucket.name}</div>
        </div>
        <div>
          <div className="text-[11.5px] text-ink-3">Versioning</div>
          <div className="mt-1 inline-flex items-center gap-1.5 font-mono text-[13px] text-ink">
            <span
              className={`h-1.5 w-1.5 rounded-full ${
                versioningLabel === "enabled" ? "bg-ok-dot" : versioningLabel === "unknown" ? "bg-ink-3" : "bg-warn-dot"
              }`}
            />
            {versioningLabel}
          </div>
        </div>
        <div>
          <div className="text-[11.5px] text-ink-3">Object Lock</div>
          <div className="mt-1 inline-flex items-center gap-1.5 font-mono text-[13px] text-ink">
            <span className={`h-1.5 w-1.5 rounded-full ${bucket.object_lock ? "bg-ok-dot" : "bg-ink-3"}`} />
            {bucket.object_lock ? "enabled" : "off"}
          </div>
        </div>
        <div>
          <div className="text-[11.5px] text-ink-3">Last successful upload</div>
          <div className="mt-1 font-mono text-[12.5px] text-ink">{formatUploadTime(bucket.last_upload)}</div>
        </div>
      </div>
      <BucketGC onCollected={onCollected} />
      {bucket.warning && (
        <div
          className={`flex items-center gap-2 border-t border-line px-5 py-3 text-[12.5px] ${
            bucket.healthy ? "bg-surface-2 text-warn" : "bg-err-bg text-err"
          }`}
        >
          <Warning className="h-4 w-4 shrink-0" />
          <span>{bucket.warning}</span>
        </div>
      )}
    </div>
  );
}

export function SnapshotsPage({
  isAdmin,
  onNotify,
  onFork,
  onRestore,
}: {
  isAdmin: boolean;
  onNotify: (msg: string) => void;
  onFork: (snap: Snapshot) => void;
  onRestore: (snap: Snapshot) => void;
}) {
  const [filter, setFilter] = useState<"all" | "box" | "template">("all");
  const [load, reload] = useLoad(() => api.listSnapshots(), [], "Failed to load snapshots");
  const [bucketLoad, reloadBucket] = useLoad(
    () => (isAdmin ? api.getBucket() : Promise.resolve(null)),
    [isAdmin],
    "Failed to load backup bucket",
  );
  const snapshots = load.data ?? [];
  const loading = load.status === "loading" || (isAdmin && bucketLoad.status === "loading");

  const visible = snapshots.filter((s) => {
    if (filter === "template") return s.kind === "template";
    if (filter === "box") return s.kind !== "template";
    return true;
  });

  const handleRefresh = () => {
    void reload();
    if (isAdmin) void reloadBucket();
  };

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Snapshots</h1>
          <p className="mt-1 text-[13.5px] text-ink-2">
            Local Firecracker checkpoints, durable S3 backups, and template versions.
          </p>
        </div>
        <button
          type="button"
          onClick={handleRefresh}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
        >
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          Refresh
        </button>
      </div>

      {isAdmin && (
        <BucketPanel
          bucket={bucketLoad.data ?? null}
          loading={bucketLoad.status === "loading"}
          error={bucketLoad.status === "error" ? bucketLoad.error : null}
          onNotify={onNotify}
          onCollected={handleRefresh}
        />
      )}

      <div className="mb-4 inline-flex overflow-hidden rounded-[2px] border border-line-2">
        {(
          [
            ["all", "All"],
            ["box", "Box snapshots"],
            ["template", "Templates"],
          ] as const
        ).map(([k, label]) => (
          <button
            key={k}
            type="button"
            onClick={() => setFilter(k)}
            className={`h-11 border-r border-line px-4 text-[13px] last:border-r-0 ${
              filter === k ? "bg-accent-bg font-medium text-ink" : "text-ink-2 hover:bg-surface-2 hover:text-ink"
            }`}
          >
            {label}
          </button>
        ))}
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Snapshot</th>
              <th className="px-5 py-3.5">Kind</th>
              <th className="px-5 py-3.5">Storage</th>
              <th className="px-5 py-3.5">Machine</th>
              <th className="px-5 py-3.5">Size</th>
              <th className="px-5 py-3.5 text-right">Actions</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {visible.length === 0 && loading ? (
              <SkeletonRows cols={6} rows={3} rowHeightClass="h-11" />
            ) : visible.length === 0 ? (
              <tr>
                <td colSpan={6} className="px-4 py-6 text-center text-ink-3">
                  {load.status === "error" ? load.error : "No snapshots recorded yet."}
                </td>
              </tr>
            ) : (
              visible.map((s) => (
                <tr key={s.id} className="hover:bg-surface-2">
                  <td className="px-5 py-4 font-mono font-medium text-ink">{s.id}</td>
                  <td className="px-5 py-4">
                    <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-[11px] text-ink-2">
                      {s.kind}
                    </span>
                  </td>
                  <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">
                    {s.local ? "local" : "remote"} · bucket: {s.bucket}
                  </td>
                  <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">{s.worker || "—"}</td>
                  <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">
                    {s.vcpus ? `${s.vcpus} vCPU / ${(s.mem_mib ?? 0) / 1024} GB` : "—"}
                  </td>
                  <td className="px-5 py-4 text-right">
                    <div className="inline-flex gap-1.5">
                      <button
                        type="button"
                        onClick={() => onFork(s)}
                        className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
                      >
                        Fork
                      </button>
                      <button
                        type="button"
                        onClick={() => onRestore(s)}
                        className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
                      >
                        Restore
                      </button>
                    </div>
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
    </div>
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
    <div className="border-t border-line p-5">
      {error && <div className="mb-2 text-[12.5px] text-err">{error}</div>}
      <pre
        ref={box}
        className="h-72 overflow-auto rounded-[2px] border border-line bg-surface-2 p-3 font-mono text-[11.5px] leading-[1.5] whitespace-pre-wrap text-ink-2"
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

function groupChecksByArea(checks: DoctorCheck[]): Array<{ area: string; checks: DoctorCheck[] }> {
  const groups: Array<{ area: string; checks: DoctorCheck[] }> = [];
  const byArea = new Map<string, DoctorCheck[]>();
  for (const c of checks) {
    const area = c.area || "general";
    let list = byArea.get(area);
    if (!list) {
      list = [];
      byArea.set(area, list);
      groups.push({ area, checks: list });
    }
    list.push(c);
  }
  return groups;
}

function DoctorStatusBadge({ status }: { status: DoctorCheck["status"] }) {
  const style =
    status === "ok"
      ? "border-line-2 text-ok"
      : status === "warn"
        ? "border-warn text-warn"
        : "border-err-line bg-err-bg text-err";
  return (
    <span className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-[11px] uppercase ${style}`}>
      {status}
    </span>
  );
}

function MachineDoctorPanel({
  load,
  onRerun,
  panelRef,
}: {
  load: Load<DoctorResult | null>;
  onRerun: () => void;
  panelRef: React.RefObject<HTMLElement | null>;
}) {
  const doctor = load.data ?? null;
  const loading = load.status === "loading";
  const checks = doctor?.checks ?? [];
  const okCount = checks.filter((c) => c.status === "ok").length;
  const warnCount = checks.filter((c) => c.status === "warn").length;
  const failCount = checks.filter((c) => c.status === "fail").length;
  const groups = groupChecksByArea(checks);

  return (
    <section ref={panelRef} id="machine-doctor" className="mt-10">
      <div className="mb-4 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h2 className="text-[18px] font-medium tracking-[-0.01em]">Doctor</h2>
          <p className="mt-1 text-[13px] text-ink-2">
            Checks config, logins, bucket, machines, and box placement.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          {doctor && (
            <div className="flex flex-wrap items-center gap-2 font-mono text-[11.5px] text-ink-3">
              <span className="text-ok">{okCount} ok</span>
              <span>·</span>
              <span className={warnCount > 0 ? "text-warn" : ""}>{warnCount} warn</span>
              <span>·</span>
              <span className={failCount > 0 ? "text-err" : ""}>{failCount} fail</span>
              {doctor.version && (
                <>
                  <span>·</span>
                  <span>hutchd {doctor.version}</span>
                </>
              )}
            </div>
          )}
          <button
            type="button"
            disabled={loading}
            onClick={onRerun}
            className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            {loading ? "Running..." : "Re-run"}
          </button>
        </div>
      </div>

      {load.status === "error" && (
        <div className="mb-4 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-[12.5px] text-err">
          {load.error}
        </div>
      )}

      {!doctor ? (
        loading && (
          <div role="status" aria-label="Running machine doctor" className="space-y-4">
            <div className="rounded-[2px] border border-line bg-surface">
              <div className="border-b border-line px-5 py-2.5">
                <SkeletonLine width="72px" className="h-[11px] opacity-70" />
              </div>
              <div className="divide-y divide-line">
                {[0, 1, 2].map((i) => (
                  <div key={i} className="space-y-2 px-5 py-3.5">
                    <div className="flex items-center gap-2">
                      <SkeletonLine width="34px" className="h-[20px]" />
                      <SkeletonLine width={i === 0 ? "140px" : i === 1 ? "180px" : "120px"} className="h-[13px]" />
                    </div>
                    <SkeletonLine width={i === 0 ? "62%" : "48%"} className="h-[11px] opacity-60" />
                  </div>
                ))}
              </div>
            </div>
          </div>
        )
      ) : groups.length === 0 ? (
        <div className="rounded-[2px] border border-line bg-surface p-8 text-center text-[13px] text-ink-3">
          No checks returned.
        </div>
      ) : (
        <div className="space-y-4">
          {groups.map((g) => (
            <div key={g.area} className="rounded-[2px] border border-line bg-surface">
              <div className="border-b border-line px-5 py-2.5 font-mono text-[11.5px] font-medium text-ink-3">
                {g.area}
              </div>
              <div className="divide-y divide-line">
                {g.checks.map((c, idx) => (
                  <div key={`${g.area}-${c.name}-${idx}`} className="px-5 py-3.5 text-[12.5px]">
                    <div className="flex flex-wrap items-center gap-2">
                      <DoctorStatusBadge status={c.status} />
                      <span className="font-mono font-medium text-ink">{c.name}</span>
                    </div>
                    {c.detail && <div className="mt-1 break-words text-ink-2">{c.detail}</div>}
                    {c.fix && <div className="mt-1 break-words font-mono text-[11.5px] text-ink-3">Fix: {c.fix}</div>}
                  </div>
                ))}
              </div>
            </div>
          ))}
        </div>
      )}
    </section>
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
  const pts = sparklinePoints(values, 140, 24, maxFloor);
  return (
    <svg
      viewBox="0 0 140 24"
      preserveAspectRatio="none"
      role="img"
      aria-label={label}
      className="mt-1.5 h-6 w-full rounded-[1px] border border-line bg-surface-2"
    >
      {pts && (
        <polyline
          fill="none"
          stroke={stroke}
          strokeWidth="1.5"
          strokeLinejoin="round"
          strokeLinecap="round"
          points={pts}
        />
      )}
    </svg>
  );
}

function workerTelemetryKey(w: Worker): string {
  return JSON.stringify([w.online, w.used_mib ?? 0, w.load ?? null, w.mem_pressure ?? null, w.disk ?? null]);
}
export function MachinesPage({
  loaded = true,
  workers,
  boxes,
  canLogs,
  onAddMachine,
  onUpgrade,
  onReload,
  onLeadMoved,
  onNotify,
}: {
  loaded?: boolean | undefined;
  workers: Worker[];
  boxes: Box[];
  /** The token may read hutchd's log, upgrade machines, hand the lead over, run machine doctor, and manage the tailnet (admin, non-project). */
  canLogs: boolean;
  onAddMachine: () => void;
  onUpgrade: (version?: string) => void;
  onReload: () => void;
  /** The console reached the new lead after a handover: load everything from it again. */
  onLeadMoved: () => void;
  onNotify: (msg: string) => void;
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
  const doctorRef = useRef<HTMLElement | null>(null);
  const [doctorLoad, reloadDoctor] = useLoad(
    () => (canLogs ? api.doctor() : Promise.resolve<DoctorResult | null>(null)),
    [canLogs],
    "Failed to run machine doctor",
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
          return null;
        }
      }),
    ).then((results) => {
      if (cancelled) return;
      setMetricsByWorker((prev) => {
        const next = { ...prev };
        for (const r of results) {
          if (r) next[r[0]] = r[1];
        }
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

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Machines</h1>
          <p className="mt-1 text-[13.5px] text-ink-2">
            Self-hosted worker nodes, memory reservations, and disk pools.
          </p>
        </div>
        <div className="flex items-center gap-3">
          {loaded ? (
            <span className="font-mono text-[11.5px] text-ink-3">{workers.length} total</span>
          ) : (
            <SkeletonLine width="48px" className="h-[11px]" />
          )}
          {canLogs && (
            <>
              <button
                type="button"
                onClick={() => {
                  doctorRef.current?.scrollIntoView({ behavior: "smooth", block: "start" });
                  void reloadDoctor();
                }}
                className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
              >
                <ShieldCheck className="h-3.5 w-3.5" />
                Doctor
              </button>
              <button
                type="button"
                onClick={() => {
                  if (!upgradeOpen && behindCount > 0 && lead?.version) {
                    setUpgradeVersion(lead.version);
                  }
                  setUpgradeOpen((v) => !v);
                }}
                className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13.5px] font-medium text-ink hover:border-line-strong hover:bg-surface-2"
              >
                Upgrade
              </button>
            </>
          )}
          <button
            type="button"
            onClick={onAddMachine}
            className="inline-flex h-11 items-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13.5px] font-medium text-cta-ink hover:bg-cta-hover"
          >
            <Plus className="h-3.5 w-3.5" />
            Add machine
          </button>
        </div>
      </div>

      {canLogs && upgradeOpen && (
        <form
          onSubmit={(e) => {
            e.preventDefault();
            setUpgradeOpen(false);
            onUpgrade(upgradeVersion.trim() || undefined);
          }}
          className="mb-5 flex flex-wrap items-end justify-between gap-3 rounded-[2px] border border-line bg-surface p-4"
        >
          <div className="min-w-[240px] flex-1">
            <label htmlFor="upgrade-version" className="block text-[11.5px] font-medium text-ink-2">
              Target release version
            </label>
            <input
              id="upgrade-version"
              type="text"
              value={upgradeVersion}
              onChange={(e) => setUpgradeVersion(e.target.value)}
              placeholder={lead?.version || "v0.3.0"}
              className="mt-1.5 h-10 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink placeholder:text-ink-3 focus:border-accent focus:outline-none"
            />
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => setUpgradeOpen(false)}
              className="h-10 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              Cancel
            </button>
            <button
              type="submit"
              className="h-10 rounded-[2px] bg-cta px-4 text-[12.5px] font-medium text-cta-ink hover:bg-cta-hover"
            >
              Start upgrade
            </button>
          </div>
        </form>
      )}

      {workers.length > 0 && (
        <details className="mb-4 text-[12.5px]">
          <summary className="w-fit cursor-pointer text-ink-2">Check a custom box size</summary>
          <form
            className="mt-2 flex flex-wrap items-end gap-2.5"
            onSubmit={(ev) => {
              ev.preventDefault();
              const form = new FormData(ev.currentTarget);
              setCustomSize({ cpu: Number(form.get("cpu")), memMiB: Number(form.get("memory")) });
            }}
            onReset={() => setCustomSize(undefined)}
          >
            <label className="grid gap-1 text-ink-2">
              vCPUs
              <input name="cpu" type="number" min="1" max="64" required className="h-10 w-24 rounded-[2px] border border-line-2 bg-bg px-2 text-ink" />
            </label>
            <label className="grid gap-1 text-ink-2">
              Memory (MiB)
              <input name="memory" type="number" min="1" max="524288" required className="h-10 w-32 rounded-[2px] border border-line-2 bg-bg px-2 text-ink" />
            </label>
            <button type="submit" className="h-10 rounded-[2px] border border-line-2 px-3 hover:bg-surface-2">Check size</button>
            {customSize && (
              <button type="reset" className="h-10 rounded-[2px] border border-line-2 px-3 hover:bg-surface-2">Clear</button>
            )}
          </form>
        </details>
      )}

      {capacity.status === "error" && (
        <p role="alert" className="mb-4 text-[12.5px] text-err">
          Box capacity unavailable. {capacity.error}
        </p>
      )}

      <div className="space-y-4">
        {!loaded ? (
          <div role="status" aria-label="Loading machines" className="rounded-[2px] border border-line bg-surface">
            <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
              <div className="flex items-center gap-2.5">
                <span className="skeleton h-2 w-2 rounded-full" aria-hidden />
                <SkeletonLine width="96px" className="h-[13px]" />
                <SkeletonLine width="44px" className="h-[20px] opacity-60" />
                <SkeletonLine width="120px" className="h-[11px] opacity-50" />
              </div>
              <div className="flex gap-2">
                <SkeletonLine width="98px" className="h-11" />
                <SkeletonLine width="64px" className="h-11" />
                <SkeletonLine width="68px" className="h-11" />
              </div>
            </div>
            <div className="grid grid-cols-1 gap-5 p-5 sm:grid-cols-3">
              {[0, 1, 2].map((i) => (
                <div key={i} className="space-y-2">
                  <SkeletonLine width="42%" className="h-[11px] opacity-60" />
                  <SkeletonLine width="78%" className="h-[13px]" />
                  <SkeletonLine width="60%" className="h-[11px] opacity-60" />
                </div>
              ))}
            </div>
            <div className="border-t border-line px-5 py-4">
              <SkeletonLine width="72px" className="h-[13px]" />
              <SkeletonLine width="260px" className="mt-2 h-[11px] opacity-60" />
              <div className="mt-3 grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
                {[0, 1, 2, 3].map((i) => (
                  <div key={i} className="space-y-2 rounded-[2px] border border-line p-2.5">
                    <SkeletonLine width="70%" />
                    <SkeletonLine width="35%" className="opacity-60" />
                  </div>
                ))}
              </div>
            </div>
          </div>
        ) : workers.length === 0 ? (
          <div className="rounded-[2px] border border-line bg-surface p-8 text-center text-[13.5px] text-ink-3">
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
              <div key={w.id} className="rounded-[2px] border border-line bg-surface">
                <div className="flex flex-wrap items-center justify-between gap-3 border-b border-line px-5 py-3.5">
                  <div className="flex items-center gap-2.5">
                    <span className={`h-2 w-2 rounded-full ${w.online ? "bg-ok-dot" : "bg-err"}`} />
                    <span className="font-mono text-[13px] font-semibold text-ink">{w.name}</span>
                    {w.lead && (
                      <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-[11px] text-ink-2">
                        lead
                      </span>
                    )}
                    {w.draining && (
                      <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-[11px] text-warn">
                        draining
                      </span>
                    )}
                    {isBehindLead(w, lead) && (
                      <span className="rounded-[2px] border border-warn px-1.5 py-0.5 font-mono text-[11px] text-warn">
                        behind lead
                      </span>
                    )}
                    <span className="font-mono text-[11.5px] text-ink-3">
                      {w.class || w.arch || "linux"} · {w.version || "dev"}
                    </span>
                  </div>
                  <div className="flex flex-wrap items-center gap-2">
                    {canLogs && isBehindLead(w, lead) && (
                      <button
                        type="button"
                        onClick={() => onUpgrade(lead?.version)}
                        className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover"
                      >
                        Upgrade
                      </button>
                    )}
                    <button
                      type="button"
                      aria-label={`Copy SSH for ${w.name}`}
                      onClick={() => void copyText(sshCommand).then(() => onNotify(`Copied ${sshCommand}`),
                        (err: unknown) => onNotify(errText(err, "Failed to copy command")))}
                      className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
                    >
                      <Copy className="h-3.5 w-3.5" />
                      Copy SSH
                    </button>
                    {canLogs && w.online && (
                      <button
                        type="button"
                        onClick={() => setLogsId(logsId === w.id ? null : w.id)}
                        className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
                      >
                        {logsId === w.id ? "Hide logs" : "Logs"}
                      </button>
                    )}
                    {canLogs && !w.lead && w.online && (
                      <button
                        type="button"
                        disabled={!!lead && w.version !== lead.version}
                        title={lead && w.version !== lead.version ? `Upgrade ${w.name} to ${lead.version ?? "the lead's version"} first` : undefined}
                        onClick={() => setLeadTarget(w)}
                        className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
                      >
                        Make lead
                      </button>
                    )}
                    <button
                      type="button"
                      disabled={busyId === w.id}
                      onClick={() => void toggleDrain(w)}
                      className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
                    >
                      {w.draining ? "Undrain" : "Drain"}
                    </button>
                    {!w.lead && (
                      <button
                        type="button"
                        disabled={busyId === w.id}
                        onClick={() => void handleRemove(w)}
                        className="inline-flex h-11 items-center gap-1 rounded-[2px] border border-line-2 px-4 text-[13px] text-err hover:border-err-line hover:bg-err-bg disabled:opacity-45"
                      >
                        <Trash2 className="h-3.5 w-3.5" />
                        Remove
                      </button>
                    )}
                  </div>
                </div>

                <div className="grid grid-cols-1 gap-5 p-5 sm:grid-cols-3">
                  <div>
                    <div className="text-[11.5px] text-ink-3">CPU &amp; boxes</div>
                    <div className="mt-1 font-mono text-[13.5px] text-ink">
                      {w.cpus} cores · {running} running / {hosted.length} total
                    </div>
                    <div className="mt-1.5 font-mono text-[11.5px] text-ink-2">
                      {w.load
                        ? `load ${w.load.load1.toFixed(2)} / ${w.load.load5.toFixed(2)} / ${w.load.load15.toFixed(2)}`
                        : "load —"}
                    </div>
                  </div>
                  <div>
                    <div className="flex items-center justify-between text-[11.5px] text-ink-3">
                      <span>Memory</span>
                      <span className="font-mono text-ink-2">
                        {formatGiB(w.used_mib ?? 0)} / {formatGiB(w.reserved_mib ?? 0)} res / {formatGiB(w.mem_mib)}
                      </span>
                    </div>
                    <div className="relative mt-2 h-1.5 overflow-hidden rounded-[1px] border border-line bg-surface-2">
                      <div className="absolute inset-y-0 left-0 bg-accent-line/40" style={{ width: `${resPct}%` }} />
                      <div className="absolute inset-y-0 left-0 bg-accent" style={{ width: `${usedPct}%` }} />
                    </div>
                    <div
                      className={`mt-1.5 font-mono text-[11.5px] ${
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
                    <div className="flex items-center justify-between text-[11.5px] text-ink-3">
                      <span>Disk</span>
                      <span className="font-mono text-ink-2">
                        {diskTotal > 0
                          ? `${diskUsedPct.toFixed(0)}% used · ${formatBytesGiB(diskFree)} free / ${formatBytesGiB(diskTotal)}`
                          : "—"}
                      </span>
                    </div>
                    {diskTotal > 0 && (
                      <div className="mt-2 h-1.5 overflow-hidden rounded-[1px] border border-line bg-surface-2">
                        <div
                          className={`h-full ${diskUsedPct >= 90 ? "bg-err" : diskUsedPct >= 80 ? "bg-warn-dot" : "bg-ok-dot"}`}
                          style={{ width: `${Math.min(100, Math.round(diskUsedPct))}%` }}
                        />
                      </div>
                    )}
                  </div>
                </div>
                {samples.length > 0 && (
                  <div className="grid grid-cols-1 gap-4 border-t border-line px-5 py-3.5 sm:grid-cols-3">
                    <div>
                      <div className="flex items-center justify-between font-mono text-[11px] text-ink-3">
                        <span>Load 1m (1h)</span>
                        <span>peak {loadPeak.toFixed(2)}</span>
                      </div>
                      <Sparkline
                        values={loadSeries}
                        stroke="var(--accent)"
                        maxFloor={Math.max(1, w.cpus)}
                        label={`${w.name} 1h CPU load history`}
                      />
                    </div>
                    <div>
                      <div className="flex items-center justify-between font-mono text-[11px] text-ink-3">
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
                      <div className="flex items-center justify-between font-mono text-[11px] text-ink-3">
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
                <section aria-label={`Box capacity on ${w.name}`} className="border-t border-line px-5 py-4">
                  <h2 className="text-[13px] font-medium text-ink">Box sizes</h2>
                  {!w.online || !w.mem_mib ? (
                    <p className="mt-2 text-[12.5px] text-ink-3">{w.online ? "No capacity reported" : "Machine offline"}</p>
                  ) : capacity.status !== "error" && !capacity.data ? (
                    <>
                      <div className="mt-1 flex h-[18px] items-center">
                        <SkeletonLine width="260px" className="h-[11px] opacity-60" />
                      </div>
                      <div className="mt-3 grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
                        {[0, 1, 2, 3].map((i) => (
                          <div key={i} className="space-y-2 rounded-[2px] border border-line p-2.5">
                            <SkeletonLine width="70%" />
                            <SkeletonLine width="35%" className="opacity-60" />
                          </div>
                        ))}
                      </div>
                    </>
                  ) : capacity.status !== "error" && capacity.data && (
                    <>
                      <p className="mt-1 text-[12.5px] text-ink-3">
                        Estimated additional boxes at full memory use.
                        {capacity.data.some((size) => size.caps?.includes(w.name)) &&
                          " gVisor may fit more when boxes use less than their caps."}
                      </p>
                      <ul className="mt-3 grid gap-2 sm:grid-cols-2 lg:grid-cols-4">
                        {capacity.data.map((size) => {
                          const count = size.fits[w.name];
                          return (
                            <li key={`${size.cpu}/${size.memory}`} className="rounded-[2px] border border-line p-2.5 text-[12.5px]">
                              <div className="font-mono text-ink">{size.cpu} vCPU, {size.memory}</div>
                              <div className={count ? "text-ink" : "text-ink-3"}>
                                {typeof count === "number" ? `${count} fit` : "Unavailable"}
                              </div>
                            </li>
                          );
                        })}
                      </ul>
                    </>
                  )}
                </section>
                {logsId === w.id && <MachineLogs id={w.id} />}
              </div>
            );
          })
        )}
      </div>
      {leadTarget && (
        <MakeLeadModal target={leadTarget} lead={lead} onClose={() => setLeadTarget(null)} onLeadMoved={onLeadMoved} />
      )}
      {canLogs && <TailnetPanel onNotify={onNotify} />}
      {canLogs && <MachineDoctorPanel load={doctorLoad} onRerun={() => void reloadDoctor()} panelRef={doctorRef} />}
    </div>
  );
}

export function APIKeysPage({
  currentTokenId,
  onCreateKey,
  onNotify,
}: {
  currentTokenId?: string | undefined;
  onCreateKey: () => void;
  onNotify: (msg: string) => void;
}) {
  const [load, reload] = useLoad(() => api.listTokens(), [], "Failed to load API keys");
  const tokens = load.data ?? [];
  const loading = load.status === "loading";

  const handleRevoke = async (tok: APIToken) => {
    try {
      await api.deleteToken(tok.id);
      void reload();
      onNotify(`Revoked key ${tok.name}`);
    } catch (err) {
      onNotify(errText(err, "Failed to revoke key"));
    }
  };

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">API keys</h1>
          <p className="mt-1 text-[13.5px] text-ink-2">
            Bearer tokens for <span className="font-mono">/v1</span> and <span className="font-mono">/mcp</span>. Secrets show once; hutchd stores only a hash.
          </p>
        </div>
        <button
          type="button"
          onClick={onCreateKey}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13.5px] font-medium text-cta-ink hover:bg-cta-hover"
        >
          <Plus className="h-3.5 w-3.5" />
          Create key
        </button>
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Name</th>
              <th className="px-5 py-3.5">Scopes</th>
              <th className="px-5 py-3.5">Boxes</th>
              <th className="px-5 py-3.5">Last used</th>
              <th className="px-5 py-3.5">Expires</th>
              <th className="px-5 py-3.5 text-right"></th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {tokens.length === 0 && loading ? (
              <SkeletonRows cols={6} rows={3} rowHeightClass="h-11" />
            ) : tokens.length === 0 ? (
              <tr>
                <td colSpan={6} className="px-4 py-6 text-center text-ink-3">
                  {load.status === "error" ? load.error : "No API keys created yet."}
                </td>
              </tr>
            ) : (
              tokens.map((tok) => {
                const isCurrent = tok.id === currentTokenId;
                return (
                  <tr key={tok.id} className="hover:bg-surface-2">
                    <td className="px-5 py-4">
                      <div className="font-mono text-[13.5px] font-medium text-ink">{tok.name}</div>
                      <div className="font-mono text-[11px] text-ink-3">
                        {tok.id} · created {new Date(tok.created).toLocaleDateString()}
                      </div>
                    </td>
                    <td className="px-5 py-4">
                      <div className="flex flex-wrap gap-1">
                        {tok.scopes.map((sc) => (
                          <span
                            key={sc}
                            className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-[11px] text-ink-2"
                          >
                            {sc}
                          </span>
                        ))}
                      </div>
                    </td>
                    <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">
                      {tok.boxes && tok.boxes.length > 0 ? tok.boxes.join(", ") : "all"}
                    </td>
                    <td className="px-5 py-4 text-[12px] text-ink-2">
                      {tok.last_used ? new Date(tok.last_used).toLocaleString() : "never"}
                    </td>
                    <td className="px-5 py-4 text-[12px] text-ink-2">
                      {tok.expires ? new Date(tok.expires).toLocaleDateString() : "never"}
                    </td>
                    <td className="px-5 py-4 text-right">
                      {isCurrent ? (
                        <span className="inline-block rounded-[2px] border border-line-2 px-2 py-0.5 font-mono text-[11px] text-ink-3">
                          this session
                        </span>
                      ) : (
                        <button
                          type="button"
                          onClick={() => void handleRevoke(tok)}
                          className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-err hover:border-err-line hover:bg-err-bg"
                        >
                          Revoke
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>
      <p className="mt-3 font-mono text-[11.5px] text-ink-3">
        Scopes: boxes:read · boxes:write · exec · run · events · logins · admin (admin implies all).
      </p>
      <WebhooksSection onNotify={onNotify} />
    </div>
  );
}

function lastDelivery(h: Webhook): string {
  if (!h.last_at) return "never";
  const at = new Date(h.last_at).toLocaleString();
  return h.last_error ? `failed ${at}: ${h.last_error}` : `${String(h.last_status ?? "")} ${at}`;
}

/** Webhook endpoints: the box events hutchd posts, signed, and how the last one went. */
function WebhooksSection({ onNotify }: { onNotify: (msg: string) => void }) {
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
    <div className="mt-10">
      <h2 className="text-[18px] font-medium tracking-[-0.01em]">Webhooks</h2>
      <p className="mt-1 text-[13.5px] text-ink-2">
        hutchd posts each box event to these URLs as a <span className="font-mono">hutch events --json</span> line, signed with the
        endpoint&apos;s secret in <span className="font-mono">Hutch-Signature</span>. Failed deliveries are retried for about 7 minutes.
      </p>

      <div className="mt-4 rounded-[2px] border border-line bg-surface p-4">
        <div className="flex flex-wrap gap-2">
          <input
            type="url"
            value={url}
            onChange={(e) => setUrl(e.target.value)}
            placeholder="https://example.com/hutch"
            aria-label="Webhook URL"
            className="h-11 min-w-[240px] flex-1 rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
          />
          <button
            type="button"
            disabled={!url.trim() || busy === "add"}
            onClick={() => void add()}
            className="inline-flex h-11 items-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-50"
          >
            <Plus className="h-3.5 w-3.5" />
            Add webhook
          </button>
        </div>
        <div className="mt-3 flex flex-wrap gap-x-4 gap-y-2 text-[12.5px] text-ink-2">
          {WEBHOOK_EVENTS.map((ev) => (
            <label key={ev} className="inline-flex items-center gap-1.5 font-mono">
              <input
                type="checkbox"
                checked={events.includes(ev)}
                onChange={(e) => setEvents(e.target.checked ? [...events, ev] : events.filter((x) => x !== ev))}
              />
              {ev}
            </label>
          ))}
          <span className="text-ink-3">(none checked: all)</span>
        </div>
        {secret && (
          <div className="mt-3 rounded-[2px] border border-line-2 bg-bg p-3 text-[12.5px]">
            <div className="text-ink-2">Secret, shown once:</div>
            <div className="mt-1 flex flex-wrap items-center gap-2">
              <code className="break-all font-mono text-ink">{secret}</code>
              <button
                type="button"
                onClick={() => void copyText(secret).then(() => onNotify("Copied webhook secret"))}
                className="h-9 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink-2 hover:bg-surface-2"
              >
                Copy
              </button>
              <button type="button" onClick={() => setSecret(null)} className="h-9 px-2 text-[12.5px] text-ink-3">
                Done
              </button>
            </div>
          </div>
        )}
      </div>

      <div className="mt-4 overflow-x-auto rounded-[2px] border border-line bg-surface">
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">URL</th>
              <th className="px-5 py-3.5">Events</th>
              <th className="px-5 py-3.5">Last delivery</th>
              <th className="px-5 py-3.5 text-right"></th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {hooks.length === 0 && load.status === "loading" ? (
              <SkeletonRows cols={4} rows={2} rowHeightClass="h-11" />
            ) : hooks.length === 0 ? (
              <tr>
                <td colSpan={4} className="px-4 py-6 text-center text-ink-3">
                  {load.status === "error" ? load.error : "No webhooks yet."}
                </td>
              </tr>
            ) : (
              hooks.map((h) => (
                <tr key={h.id} className="hover:bg-surface-2">
                  <td className="px-5 py-4">
                    <div className="break-all font-mono text-[13px] text-ink">{h.url}</div>
                    <div className="font-mono text-[11px] text-ink-3">{h.id}</div>
                  </td>
                  <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">{h.events.length > 0 ? h.events.join(", ") : "all"}</td>
                  <td className={`px-5 py-4 text-[12px] ${h.last_error ? "text-err" : "text-ink-2"}`}>{lastDelivery(h)}</td>
                  <td className="whitespace-nowrap px-5 py-4 text-right">
                    <button
                      type="button"
                      disabled={busy === h.id}
                      onClick={() => void test(h)}
                      className="mr-2 h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:bg-surface-2 disabled:opacity-50"
                    >
                      Test
                    </button>
                    <button
                      type="button"
                      disabled={busy === h.id}
                      onClick={() => remove(h)}
                      className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-err hover:border-err-line hover:bg-err-bg disabled:opacity-50"
                    >
                      Remove
                    </button>
                  </td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

export function AgentsPage({ onNotify }: { onNotify: (msg: string) => void }) {
  const [sealing, setSealing] = useState<"api_key" | "provider" | null>(null);
  const [removing, setRemoving] = useState<string | null>(null);
  // The OAuth wizard: open with an adapter preselected, or "" for the default.
  const [loggingIn, setLoggingIn] = useState<string | null>(null);
  // Each part fails alone (to empty), so the page always loads.
  const [state, load] = useLoad(
    async () => {
      const [authRes, agentList, usageRes, oauthList, identity, configs] = await Promise.all([
        api.authStatus().catch(() => ({ entries: [] })),
        api.listAgents().catch(() => []),
        api.authUsage().catch(() => ({ usage: [] })),
        api.oauthAdapters().catch(() => []),
        api.keysIdentity().catch(() => null),
        api.getConfig().catch(() => null),
      ]);
      return {
        entries: authRes.entries as AuthEntry[],
        agents: agentList as AgentInfo[],
        // null from a hutchd older than HUTCH-209 that hasn't counted any yet.
        usage: usageRes.usage ?? [],
        // Adapters hutchd can sign in to, so a row can offer "Log in".
        oauthReady: new Set(oauthList.filter((a) => a.flow).map((a) => a.name)),
        identity,
        userConfig: configs?.user ?? null,
      };
    },
    [],
    "Failed to load logins",
  );
  const loading = state.status === "loading";
  const {
    entries = [],
    agents = [],
    usage = [],
    oauthReady = new Set<string>(),
    identity = null,
    userConfig = null,
  } = state.data ?? {};

  const remove = async (e: AuthEntry) => {
    const how = removalOf(e);
    if (!how || !window.confirm(how.confirm)) return;
    setRemoving(e.name);
    try {
      await api.removeAuth(e.name, how.kind);
      onNotify(`Removed ${e.name}`);
      await load();
    } catch (err) {
      onNotify(errText(err, `Failed to remove ${e.name}`));
    } finally {
      setRemoving(null);
    }
  };

  return (
    <div className="w-full space-y-6">
      {sealing && (
        <SealAuthModal
          mode={sealing}
          agents={agents.map((a) => a.name)}
          onClose={() => setSealing(null)}
          onSealed={(entry) => {
            setSealing(null);
            onNotify(`Sealed ${entry.name}`);
            void load();
          }}
        />
      )}
      {loggingIn !== null && (
        <OAuthLoginModal
          initialAdapter={loggingIn || undefined}
          onClose={() => setLoggingIn(null)}
          onDone={(name) => {
            setLoggingIn(null);
            onNotify(`Logged in ${name}`);
            void load();
          }}
        />
      )}
      <div className="flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Agents &amp; Proxying</h1>
          <p className="mt-1 text-[13.5px] text-ink-2">
            Auth v2 zero-secret broker and coding agent adapters with synced skills.
          </p>
        </div>
        <button
          type="button"
          onClick={() => void load()}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
        >
          <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
          Refresh
        </button>
      </div>

      <div className="flex items-center gap-2.5 rounded-[2px] border border-line bg-surface-2 px-5 py-4 text-[13.5px] text-ink-2">
        <ShieldCheck className="h-4 w-4 shrink-0 text-ok-dot" />
        <span>
          <strong className="font-medium text-ink">0 secrets in boxes.</strong> OAuth tokens and API keys remain sealed on hutchd and are injected on the wire by the per-box HTTPS proxy.
        </span>
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
          <span className="text-[12.5px] font-medium">Auth broker logins</span>
          <div className="flex flex-wrap gap-2">
            <button
              type="button"
              onClick={() => setLoggingIn("")}
              className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <KeyRound className="h-3.5 w-3.5" />
              Log in
            </button>
            <button
              type="button"
              onClick={() => setSealing("api_key")}
              className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Plus className="h-3.5 w-3.5" />
              API key
            </button>
            <button
              type="button"
              onClick={() => setSealing("provider")}
              className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <Plus className="h-3.5 w-3.5" />
              Provider
            </button>
          </div>
        </div>
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Provider</th>
              <th className="px-5 py-3.5">Kind</th>
              <th className="px-5 py-3.5">Protocol</th>
              <th className="px-5 py-3.5">Requests</th>
              <th className="px-5 py-3.5">Health</th>
              <th className="px-5 py-3.5 text-right"></th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {entries.length === 0 && loading ? (
              <SkeletonRows cols={6} rows={4} rowHeightClass="h-9" />
            ) : entries.length === 0 ? (
              <tr>
                <td colSpan={6} className="px-4 py-6 text-center text-ink-3">
                  Nothing sealed yet. Log in, add an API key or a provider, or run{" "}
                  <span className="font-mono">hutch login</span>.
                </td>
              </tr>
            ) : (
              entries.map((e) => {
                // Usage comes per box and login (an API key's as auth/<name>); a row shows its total.
                const requests = usage.filter((x) => x.login === e.name || x.login === `auth/${e.name}`).reduce((n, x) => n + x.requests, 0);
                const good = e.health === "valid" || e.health === "api_key";
                return (
                  <tr key={e.name} className="hover:bg-surface-2">
                    <td className="px-5 py-4 font-mono font-medium text-ink">
                      <span className="inline-flex items-center gap-2.5">
                        <AgentIcon agent={e.name} className="h-6 w-6 text-ink-2" />
                        {e.name}
                      </span>
                    </td>
                    <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">{e.kind || "—"}</td>
                    <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">{e.protocol || "—"}</td>
                    <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">{requests}</td>
                    <td className="px-5 py-4">
                      <span className="inline-flex items-center gap-1.5 font-mono text-[11.5px]">
                        <span
                          className={`h-1.5 w-1.5 rounded-full ${
                            good ? "bg-ok-dot" : e.health === "expiring" ? "bg-warn-dot" : "bg-err"
                          }`}
                        />
                        {e.health}
                      </span>
                    </td>
                    <td className="px-5 py-3 text-right">
                      {e.kind === "oauth" &&
                        (e.health === "missing" || e.health === "expired") &&
                        oauthReady.has(e.adapter || (e.name.split(":")[0] ?? e.name)) && (
                        <button
                          type="button"
                          onClick={() => setLoggingIn(e.adapter || (e.name.split(":")[0] ?? e.name))}
                          className="mr-2 inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
                        >
                          <KeyRound className="h-3.5 w-3.5" />
                          Log in
                        </button>
                      )}
                      {removalOf(e) && (
                        <button
                          type="button"
                          disabled={removing === e.name}
                          onClick={() => void remove(e)}
                          title={e.kind === "oauth" ? "Log out" : "Remove"}
                          className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-err hover:border-err-line hover:bg-err-bg disabled:opacity-45"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                          {e.kind === "oauth" ? "Log out" : "Remove"}
                        </button>
                      )}
                    </td>
                  </tr>
                );
              })
            )}
          </tbody>
        </table>
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <div className="border-b border-line px-5 py-4 text-[12.5px] font-medium">Agent adapters &amp; synced skills</div>
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Agent</th>
              <th className="px-5 py-3.5">Synced paths</th>
              <th className="px-5 py-3.5">Proxy hosts</th>
              <th className="px-5 py-3.5 text-right">Active threads</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {agents.length === 0 && loading && <SkeletonRows cols={4} rows={4} rowHeightClass="h-6" />}
            {agents.map((a) => (
              <tr key={a.name} className="hover:bg-surface-2">
                <td className="px-5 py-4 font-mono font-medium text-ink">
                  <span className="inline-flex items-center gap-2.5">
                    <AgentIcon agent={a.name} className="h-6 w-6 text-ink-2" />
                    {a.name}
                  </span>
                </td>
                <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">
                  {(a.sync_paths ?? []).join(", ") || "—"}
                </td>
                <td className="px-5 py-4 font-mono text-[11.5px] text-ink-2">
                  {(a.hosts ?? []).join(", ") || "—"}
                </td>
                <td className="px-5 py-4 text-right font-mono text-[12px] text-ink-2">{a.threads}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <BoxIdentityPanel identity={identity} initialUserConfig={userConfig} loading={loading} onNotify={onNotify} />
    </div>
  );
}

function BoxIdentityPanel({
  identity,
  initialUserConfig,
  loading,
  onNotify,
}: {
  identity: PublicIdentity | null;
  initialUserConfig: ConfigDoc | null;
  loading: boolean;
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
    <div className="rounded-[2px] border border-line bg-surface">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-3">
        <div>
          <span className="text-[12.5px] font-medium">Box identity</span>
          <p className="mt-0.5 text-[12px] text-ink-2">
            Signed <code>X-Hutch-Identity</code> JWTs attached by the proxy for listed HTTPS hosts.
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <a
            href="https://github.com/mouizahmed/hutch/tree/main/examples/identity"
            target="_blank"
            rel="noreferrer"
            className="inline-flex h-9 items-center rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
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
            className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
          >
            <Copy className="h-3.5 w-3.5" />
            Copy keys
          </button>
        </div>
      </div>

      <div className="grid gap-6 p-5 lg:grid-cols-2">
        <div className="space-y-3">
          <div className="text-[11.5px] font-medium text-ink-3">Issuer &amp; public keys (JWKS)</div>
          {identity ? (
            <>
              <div className="rounded-[2px] border border-line bg-surface-2 px-3 py-2 text-[12px]">
                <span className="text-ink-3">Issuer: </span>
                <code className="break-all font-mono text-ink">{identity.issuer}</code>
              </div>
              <pre className="max-h-56 overflow-auto rounded-[2px] border border-line bg-surface-2 p-3 font-mono text-[11.5px] leading-relaxed text-ink-2">
                {identityJSON}
              </pre>
            </>
          ) : loading ? (
            <>
              <div className="flex h-[36px] items-center rounded-[2px] border border-line bg-surface-2 px-3">
                <SkeletonLine width="65%" className="h-[11px]" />
              </div>
              <div className="h-44 rounded-[2px] border border-line bg-surface-2 p-3">
                <SkeletonText lines={6} className="font-mono" />
              </div>
            </>
          ) : (
            <div className="rounded-[2px] border border-line bg-surface-2 px-4 py-6 text-center text-[12.5px] text-ink-3">
              Box identity keys unavailable.
            </div>
          )}
        </div>

        <div className="space-y-3">
          <div className="text-[11.5px] font-medium text-ink-3">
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
              className="h-9 min-w-0 flex-1 rounded-[2px] border border-line-2 bg-surface px-3 font-mono text-[12.5px] text-ink placeholder:text-ink-3 focus:border-line-strong focus:outline-none"
            />
            <button
              type="submit"
              disabled={savingHost}
              className="inline-flex h-9 shrink-0 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
            >
              <Plus className="h-3.5 w-3.5" />
              {savingHost ? "Saving..." : "Add host"}
            </button>
          </form>
          {hostError && <p className="text-[12px] text-err">{hostError}</p>}

          <div className="divide-y divide-line rounded-[2px] border border-line">
            {hosts.length === 0 && loading && !userConfig ? (
              <SkeletonList rows={2} />
            ) : hosts.length === 0 ? (
              <div className="px-4 py-5 text-center text-[12.5px] text-ink-3">No identity hosts configured.</div>
            ) : (
              hosts.map((host) => (
                <div key={host} className="flex items-center justify-between gap-3 px-4 py-2.5">
                  <span className="truncate font-mono text-[12.5px] text-ink">{host}</span>
                  <button
                    type="button"
                    disabled={savingHost}
                    onClick={() => void handleRemoveHost(host)}
                    aria-label={`Remove ${host}`}
                    className="inline-flex h-8 shrink-0 items-center gap-1.5 rounded-[2px] border border-line-2 px-2.5 text-[12px] text-err hover:border-err-line hover:bg-err-bg disabled:opacity-45"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    Remove
                  </button>
                </div>
              ))
            )}
          </div>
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
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Events</h1>
          <p className="mt-1 flex items-center gap-2 text-[13.5px] text-ink-2">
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
            className="h-11 w-48 rounded-[2px] border border-line-2 bg-bg px-3.5 text-[13px] text-ink placeholder-ink-3"
          />
          <button
            type="button"
            onClick={onTogglePause}
            className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
          >
            {paused ? <Play className="h-3.5 w-3.5" /> : <Pause className="h-3.5 w-3.5" />}
            {paused ? "Resume" : "Pause"}
          </button>
        </div>
      </div>

      <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
        <table className="w-full border-collapse text-left">
          <thead>
            <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
              <th className="px-5 py-3.5">Time</th>
              <th className="px-5 py-3.5">Type</th>
              <th className="px-5 py-3.5">Subject</th>
              <th className="px-5 py-3.5">Detail</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-line text-[13.5px]">
            {filtered.length === 0 ? (
              <tr>
                <td colSpan={4} className="px-4 py-6 text-center text-ink-3">
                  Waiting for fleet events...
                </td>
              </tr>
            ) : (
              filtered.map((ev, i) => (
                <tr key={i} className="hover:bg-surface-2">
                  <td className="px-5 py-3.5 font-mono text-[11.5px] text-ink-3">{ev.ts}</td>
                  <td className="px-5 py-3.5">
                    <span className="rounded-[2px] border border-line-2 px-1.5 py-0.5 font-mono text-[11px] text-ink-2">
                      {ev.type}
                    </span>
                  </td>
                  <td className="px-5 py-3.5 font-mono text-[12px] text-ink">{ev.subject}</td>
                  <td className="px-5 py-3.5 text-[12px] text-ink-2">{ev.detail}</td>
                </tr>
              ))
            )}
          </tbody>
        </table>
      </div>
    </div>
  );
}

type ConfigTarget =
  | { kind: "effective" }
  | { kind: "machine" }
  | { kind: "user" }
  | { kind: "on"; machine: string };

function layerBadgeClass(layer: string, isOverride: boolean): string {
  if (isOverride) return "border-accent-line bg-accent-bg text-ink";
  switch (layer) {
    case "project":
      return "border-ok/40 bg-surface-2 text-ok";
    case "user":
      return "border-line-strong bg-surface-2 text-ink";
    case "machine":
      return "border-warn/50 bg-surface-2 text-warn";
    default:
      return "border-line text-ink-3";
  }
}

export function ConfigPage({ onNotify }: { onNotify: (msg: string) => void }) {
  const [configs, setConfigs] = useState<Configs | null>(null);
  const [workers, setWorkers] = useState<Worker[]>([]);
  const [projects, setProjects] = useState<Project[]>([]);
  const [startedOverrides, setStartedOverrides] = useState<string[]>([]);
  const [target, setTarget] = useState<ConfigTarget>({ kind: "effective" });
  const [draft, setDraft] = useState("");
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [valErrors, setValErrors] = useState<Array<{ line: number; message: string }>>([]);
  const [valOk, setValOk] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [testingNotify, setTestingNotify] = useState(false);
  const [notifyResult, setNotifyResult] = useState<NotifyTestResult | null>(null);
  const [notifyError, setNotifyError] = useState<string | null>(null);
  const [pushRefresh, setPushRefresh] = useState(0);

  const [effectiveProject, setEffectiveProject] = useState("");
  const [effectiveMachine, setEffectiveMachine] = useState("");
  const [effectiveQuery, setEffectiveQuery] = useState("");
  const [effectiveLayer, setEffectiveLayer] = useState<EffectiveLayerFilter>("all");
  const [explainSeq, setExplainSeq] = useState(0);

  const readDoc = (c: Configs, t: Exclude<ConfigTarget, { kind: "effective" }>) => {
    if (t.kind === "user") return c.user;
    if (t.kind === "on") return c.on?.[t.machine];
    return c.machine;
  };

  // Load raw config docs, live machines, and registered projects together.
  const [loaded] = useLoad(
    async () => {
      const [data, workerList, projectList] = await Promise.all([
        api.getConfig(),
        api.listWorkers().catch(() => [] as Worker[]),
        api.listProjects().catch(() => [] as Project[]),
      ]);
      setConfigs(data);
      setWorkers(workerList);
      setProjects(projectList);
      if (target.kind !== "effective") {
        setDraft(readDoc(data, target)?.content ?? "");
      }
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

  const [explainState, reloadExplain] = useLoad<ConfigExplainResult>(
    () =>
      api.explainConfig({
        project: effectiveProject,
        machine: effectiveMachine,
      }),
    [effectiveProject, effectiveMachine, explainSeq],
    "Failed to resolve effective configuration",
  );

  const switchTarget = (next: ConfigTarget, initialContent?: string) => {
    setTarget(next);
    setError(null);
    setValErrors([]);
    setValOk(false);
    if (next.kind === "effective") {
      setDirty(false);
      return;
    }
    if (initialContent !== undefined) {
      setDraft(initialContent);
      setDirty(false);
      return;
    }
    if (configs) {
      setDraft(readDoc(configs, next)?.content ?? "");
      setDirty(false);
    }
  };

  const startMachineOverride = (machineName: string) => {
    if (!machineName) return;
    setStartedOverrides((prev) => (prev.includes(machineName) ? prev : [...prev, machineName]));
    const existing = configs?.on?.[machineName]?.content ?? "";
    switchTarget({ kind: "on", machine: machineName }, existing || "version = 1\n");
  };

  const handleValidate = async () => {
    if (target.kind === "effective") return;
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
    if (target.kind === "effective") return;
    setSaving(true);
    setError(null);
    const name = target.kind === "user" ? "user" : "machine";
    const on = target.kind === "on" ? target.machine : undefined;
    const baseVersion = configs ? readDoc(configs, target)?.version ?? 0 : 0;
    try {
      const updated = await api.putConfig(name, draft, baseVersion, on);
      setConfigs((prev) => {
        if (!prev) return prev;
        if (target.kind === "user") return { ...prev, user: updated };
        if (target.kind === "on") return { ...prev, on: { ...(prev.on ?? {}), [target.machine]: updated } };
        return { ...prev, machine: updated };
      });
      setDirty(false);
      setValOk(true);
      setValErrors([]);
      setExplainSeq((n) => n + 1);
      onNotify("Configuration validated and saved");
    } catch (err) {
      setError(errText(err, "Failed to save configuration"));
    } finally {
      setSaving(false);
    }
  };

  const handleTestNotify = async () => {
    setTestingNotify(true);
    setNotifyError(null);
    setNotifyResult(null);
    try {
      const res = await api.testNotify();
      setNotifyResult(res);
      setPushRefresh((n) => n + 1);
      onNotify(res.ok ? "Test notification sent" : "Test notification failed; see the result below");
    } catch (err) {
      setNotifyError(errText(err, "Failed to send test notification"));
    } finally {
      setTestingNotify(false);
    }
  };

  const { withOverride, withoutOverride, allMachines } = partitionMachineOverrides(
    workers,
    configs?.on,
    startedOverrides,
  );
  const allEffectiveSettings = explainState.data?.settings ?? [];
  const filteredSettings = filterEffectiveSettings(allEffectiveSettings, effectiveQuery, effectiveLayer);
  const apiURL = window.location.origin;
  const mcpConfig = JSON.stringify({
    mcpServers: { hutch: { command: "hutch", args: ["mcp", "--url", apiURL] } },
  }, null, 2);

  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h1 className="text-[18px] font-medium tracking-[-0.01em]">Config</h1>
          <p className="mt-1 text-[13.5px] text-ink-2">
            Effective settings by layer, plus fleet, user, and per-machine TOML documents.
          </p>
        </div>
        {target.kind !== "effective" && (
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={() => void handleValidate()}
              className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              Validate
            </button>
            <button
              type="button"
              disabled={!dirty || saving}
              onClick={() => void handleSave()}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-40"
            >
              <Check className="h-3.5 w-3.5" />
              {saving ? "Saving..." : "Save"}
            </button>
          </div>
        )}
      </div>

      <div className="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-line bg-surface px-5 py-3">
        <div>
          <h2 className="text-[13px] font-medium">MCP client</h2>
          <p className="mt-1 text-[12px] text-ink-2">
            Use <code>hutch mcp --url {apiURL}</code> with <code>HUTCH_API_TOKEN</code> set in the client environment.
          </p>
        </div>
        <button
          type="button"
          onClick={() => void copyText(mcpConfig).then(() => onNotify("Copied MCP client config"),
            (err: unknown) => onNotify(errText(err, "Failed to copy MCP client config")))}
          className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface-2"
        >
          <Copy className="h-3.5 w-3.5" />
          Copy MCP config
        </button>
      </div>

      <div className="mb-4 flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          onClick={() => switchTarget({ kind: "effective" })}
          className={`h-11 rounded-[2px] border px-4 font-mono text-[13px] ${
            target.kind === "effective"
              ? "border-accent-line bg-accent-bg text-ink"
              : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
          }`}
        >
          Effective
        </button>
        <button
          type="button"
          onClick={() => switchTarget({ kind: "machine" })}
          className={`h-11 rounded-[2px] border px-4 font-mono text-[13px] ${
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
          className={`h-11 rounded-[2px] border px-4 font-mono text-[13px] ${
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
            className={`h-11 rounded-[2px] border px-4 font-mono text-[13px] ${
              target.kind === "on" && target.machine === m
                ? "border-accent-line bg-accent-bg text-ink"
                : "border-line-2 text-ink-2 hover:border-line-strong hover:text-ink"
            }`}
          >
            machine · {m}
          </button>
        ))}
        {withoutOverride.length > 0 && (
          <select
            aria-label="Add machine override"
            value=""
            onChange={(e) => startMachineOverride(e.target.value)}
            className="h-11 rounded-[2px] border border-dashed border-line-2 bg-surface px-3 font-mono text-[12.5px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            <option value="">+ Add machine override...</option>
            {withoutOverride.map((m) => (
              <option key={m} value={m}>
                {m}
              </option>
            ))}
          </select>
        )}
      </div>

      {shownError && (
        <div className="mb-3 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12px] text-err">
          {shownError}
        </div>
      )}

      {target.kind === "effective" ? (
        <div className="space-y-3">
          <div className="flex flex-wrap items-end gap-3 rounded-[2px] border border-line bg-surface p-4">
            <label className="grid min-w-[200px] flex-1 gap-1 text-[11.5px] text-ink-2">
              Project
              <select
                aria-label="Filter by project"
                value={effectiveProject}
                onChange={(e) => setEffectiveProject(e.target.value)}
                className="h-10 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink focus:border-accent focus:outline-none"
              >
                <option value="">All (no project)</option>
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.id}
                  </option>
                ))}
              </select>
            </label>
            <label className="grid min-w-[180px] flex-1 gap-1 text-[11.5px] text-ink-2">
              Machine
              <select
                aria-label="Filter by machine"
                value={effectiveMachine}
                onChange={(e) => setEffectiveMachine(e.target.value)}
                className="h-10 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink focus:border-accent focus:outline-none"
              >
                <option value="">Fleet default (no override)</option>
                {allMachines.map((m) => (
                  <option key={m} value={m}>
                    {m}
                  </option>
                ))}
              </select>
            </label>
            <label className="grid min-w-[150px] gap-1 text-[11.5px] text-ink-2">
              Layer
              <select
                aria-label="Filter by layer"
                value={effectiveLayer}
                onChange={(e) => setEffectiveLayer(e.target.value as EffectiveLayerFilter)}
                className="h-10 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink focus:border-accent focus:outline-none"
              >
                <option value="all">All layers</option>
                <option value="non-default">Non-default</option>
                <option value="machine">machine</option>
                <option value="machine-override">machine override</option>
                <option value="user">user</option>
                <option value="project">project</option>
                <option value="default">default</option>
              </select>
            </label>
            <label className="grid min-w-[200px] flex-1 gap-1 text-[11.5px] text-ink-2">
              Search
              <input
                aria-label="Filter settings"
                type="text"
                value={effectiveQuery}
                onChange={(e) => setEffectiveQuery(e.target.value)}
                placeholder="Key, value, or source..."
                className="h-10 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink placeholder:text-ink-3 focus:border-accent focus:outline-none"
              />
            </label>
            <button
              type="button"
              onClick={() => void reloadExplain()}
              className="inline-flex h-10 items-center gap-1.5 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              <RefreshCw className={`h-3.5 w-3.5 ${explainState.status === "loading" ? "animate-spin" : ""}`} />
              Refresh
            </button>
          </div>

          {explainState.status === "error" && (
            <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12px] text-err">
              {explainState.error}
            </div>
          )}

          <div className="overflow-x-auto rounded-[2px] border border-line bg-surface">
            <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-2.5 text-[12px] text-ink-2">
              {explainState.status === "loading" && allEffectiveSettings.length === 0 ? (
                <SkeletonLine width="148px" className="h-[12px]" />
              ) : (
                <span>
                  Showing <span className="font-mono text-ink">{filteredSettings.length}</span> of{" "}
                  <span className="font-mono text-ink">{allEffectiveSettings.length}</span> settings
                </span>
              )}
              <div className="flex flex-wrap items-center gap-3 font-mono text-[11.5px] text-ink-3">
                {explainState.data?.project && <span>project: {explainState.data.project}</span>}
                {explainState.data?.machine && <span>machine: {explainState.data.machine}</span>}
              </div>
            </div>
            <table className="w-full border-collapse text-left">
              <thead>
                <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
                  <th className="px-4 py-3">Key</th>
                  <th className="px-4 py-3">Value</th>
                  <th className="px-4 py-3">Layer</th>
                  <th className="px-4 py-3">Source</th>
                </tr>
              </thead>
              <tbody className="divide-y divide-line text-[12.5px]">
                {explainState.status === "loading" && allEffectiveSettings.length === 0 ? (
                  <SkeletonRows cols={4} rows={8} cellClassName="px-4 py-2.5" rowHeightClass="h-5" />
                ) : filteredSettings.length === 0 ? (
                  <tr>
                    <td colSpan={4} className="px-4 py-6 text-center text-ink-3">
                      No settings match the current filter.
                    </td>
                  </tr>
                ) : (
                  filteredSettings.map((st) => {
                    const isOverride = isMachineOverrideSetting(st);
                    const withheld = formatWithheldValue(st.withheld);
                    return (
                      <tr key={st.key} className="hover:bg-surface-2">
                        <td className="px-4 py-2.5 font-mono text-[12px] font-medium text-ink">
                          {st.key}
                        </td>
                        <td className="px-4 py-2.5 font-mono text-[12px] text-ink">
                          <span>{st.display}</span>
                          {withheld && (
                            <span className="ml-2 rounded-[2px] border border-warn/50 px-1.5 py-0.5 text-[11px] text-warn">
                              withheld: {withheld}
                            </span>
                          )}
                        </td>
                        <td className="px-4 py-2.5">
                          <span
                            className={`inline-block rounded-[2px] border px-1.5 py-0.5 font-mono text-[11px] ${layerBadgeClass(st.layer, isOverride)}`}
                          >
                            {settingLayerLabel(st)}
                          </span>
                        </td>
                        <td className="px-4 py-2.5 font-mono text-[11.5px] text-ink-2">
                          {st.source || st.layer}
                        </td>
                      </tr>
                    );
                  })
                )}
              </tbody>
            </table>
          </div>
        </div>
      ) : (
        <>
          {valErrors.length > 0 && (
            <div className="mb-3 space-y-1 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 font-mono text-[11.5px] text-err">
              {valErrors.map((e, i) => (
                <div key={i}>
                  line {e.line}: {e.message}
                </div>
              ))}
            </div>
          )}
          {valOk && valErrors.length === 0 && (
            <div className="mb-3 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2 text-[12px] text-ok">
              Valid TOML and schema.
            </div>
          )}

          <div className="relative overflow-hidden rounded-[2px] border border-line bg-surface">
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
              className="min-h-[420px] w-full resize-y bg-surface p-4 font-mono text-[12px] leading-6 text-ink placeholder-ink-3"
            />
          </div>
        </>
      )}

      <div className="mt-6 rounded-[2px] border border-line bg-surface p-4">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h2 className="text-[15px] font-medium">Notifications</h2>
            <p className="mt-0.5 text-[12.5px] text-ink-2">
              Send a test event through <code className="font-mono text-ink">notify.command</code> from{" "}
              <code className="font-mono text-ink">user.toml</code>, when it&apos;s set, and to every device below.
            </p>
          </div>
          <button
            type="button"
            disabled={testingNotify}
            onClick={() => void handleTestNotify()}
            className="h-10 rounded-[2px] border border-line-2 px-4 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-40"
          >
            {testingNotify ? "Sending..." : "Send test"}
          </button>
        </div>

        {notifyError && (
          <div className="mt-3 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12px] text-err">
            {notifyError}
          </div>
        )}

        {notifyResult && (
          <div className="mt-3 space-y-2 rounded-[2px] border border-line-2 bg-surface-2 p-3 font-mono text-[11.5px]">
            {notifyResult.command ? (
              <div className={notifyResult.exit_code === 0 ? "text-ok" : "text-err"}>
                notify.command exit status: {notifyResult.exit_code}
                {notifyResult.exit_code < 0 && notifyResult.error ? ` (${notifyResult.error})` : ""}
              </div>
            ) : (
              <div className="text-ink-3">notify.command isn&apos;t set.</div>
            )}
            <div className={(notifyResult.push.errors?.length ?? 0) > 0 ? "text-err" : "text-ink"}>
              {notifyResult.push.devices > 0
                ? `Web Push: sent to ${notifyResult.push.sent} of ${notifyResult.push.devices} device(s)` +
                  (notifyResult.push.dropped > 0 ? `, dropped ${notifyResult.push.dropped} expired` : "")
                : "Web Push: no device is subscribed."}
              {notifyResult.push.errors?.map((e) => (
                <div key={e} className="break-words">
                  {e}
                </div>
              ))}
            </div>
            {notifyResult.stdout && (
              <div>
                <div className="text-ink-3">stdout</div>
                <pre className="mt-0.5 whitespace-pre-wrap break-words text-ink">{notifyResult.stdout}</pre>
              </div>
            )}
            {notifyResult.stderr && (
              <div>
                <div className="text-ink-3">stderr</div>
                <pre className="mt-0.5 whitespace-pre-wrap break-words text-err">{notifyResult.stderr}</pre>
              </div>
            )}
            {notifyResult.command && !notifyResult.stdout && !notifyResult.stderr && (
              <div className="text-ink-3">(no output)</div>
            )}
          </div>
        )}

        <PushDevices onNotify={onNotify} refresh={pushRefresh} />
      </div>
    </div>
  );
}
