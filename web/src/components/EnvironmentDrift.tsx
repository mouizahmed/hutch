import { useState } from "react";
import { api, errText, type AppliedConfig, type EnvironmentDetail } from "../lib/api";
import { staleSummary } from "../lib/environments";
import { PixelWarning as AlertTriangle } from "./PixelIcons";

const banner = "flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-warn px-4 py-3 text-ui-body text-ink";

function appliedSummary(version: number, boxes: number, failed: number): string {
  if (!failed) return `Applied config v${version}`;
  if (failed === boxes) return `Couldn't apply config v${version}`;
  return `Applied config v${version} to ${boxes - failed} of ${boxes} boxes`;
}

/** What has moved on since the template was published and boxes were made. */
export function DriftBanners({
  detail,
  building,
  onRebuild,
  onChanged,
}: {
  detail: EnvironmentDetail;
  /** A build or publish of the template is running. */
  building: boolean;
  onRebuild: () => void;
  onChanged: () => Promise<void>;
}) {
  const [applying, setApplying] = useState(false);
  const [result, setResult] = useState<AppliedConfig | null>(null);
  const [error, setError] = useState<string | null>(null);
  const outdated = detail.outdated_boxes ?? [];
  const failed = result?.applied.filter((a) => a.error).length ?? 0;

  const apply = async () => {
    setApplying(true);
    setError(null);
    try {
      setResult(await api.applyEnvironmentConfig(detail.environment.id));
      await onChanged();
    } catch (e) {
      setError(errText(e));
    } finally {
      setApplying(false);
    }
  };

  return (
    <>
      {detail.template_stale && !building && (
        <div className={banner}>
          <span className="flex min-w-0 items-center gap-2.5">
            <AlertTriangle className="h-5 w-5 shrink-0 text-warn" />
            {staleSummary(detail.stale_reasons, detail.version_in_use)}
          </span>
          <button type="button" onClick={onRebuild} className="ui-button-secondary px-4">
            Rebuild template
          </button>
        </div>
      )}
      {outdated.length > 0 && (
        <div className={banner}>
          <span className="min-w-0 break-words">
            {outdated.length} box{outdated.length === 1 ? "" : "es"} on older config
          </span>
          <button type="button" disabled={applying} onClick={() => void apply()} className="ui-button-secondary px-4 disabled:opacity-45">
            {applying ? "Applying..." : "Apply config"}
          </button>
        </div>
      )}
      {error && <div className="rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-ui-body text-err">{error}</div>}
      {result && (
        <div className="space-y-1 rounded-[2px] bg-surface px-5 py-4 text-ui-meta">
          <div className={`text-ui-body ${failed ? "text-err" : "text-ink"}`}>{appliedSummary(result.config_version, result.applied.length, failed)}</div>
          {result.applied.map((a) => (
            <div key={a.box} className={`font-mono ${a.error ? "text-err" : "text-ink-2"}`}>
              {a.box}: {a.error ?? (a.changes.join(", ") || "no changes")}
            </div>
          ))}
          {!!result.needs_rebuild?.length && (
            <div className="text-warn">Needs a template rebuild: {result.needs_rebuild.join(", ")}</div>
          )}
        </div>
      )}
    </>
  );
}
