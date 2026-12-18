import type { Worker, WorkerDisk, WorkerMetricSample } from "./api.ts";

const ONE_HOUR_MS = 60 * 60 * 1000;
const MAX_SAMPLES = 900;

export function diskUsedPercent(disk?: WorkerDisk): number {
  if (!disk) return 0;
  if (typeof disk.used_pct === "number" && Number.isFinite(disk.used_pct)) {
    return Math.max(0, Math.min(100, disk.used_pct));
  }
  const total = disk.total ?? 0;
  const free = disk.free ?? 0;
  if (total <= 0) return 0;
  return Math.max(0, Math.min(100, ((total - free) / total) * 100));
}

export function trimMetricWindow(samples: WorkerMetricSample[], nowMs?: number): WorkerMetricSample[] {
  if (samples.length === 0) return [];
  let latest = nowMs ?? 0;
  for (const s of samples) {
    const t = Date.parse(s.at);
    if (Number.isFinite(t) && t > latest) latest = t;
  }
  const cutoff = latest - ONE_HOUR_MS;
  const kept = samples.filter((s) => {
    const t = Date.parse(s.at);
    return Number.isFinite(t) && t >= cutoff;
  });
  return kept.length > MAX_SAMPLES ? kept.slice(-MAX_SAMPLES) : kept;
}

export function appendWorkerSample(
  samples: WorkerMetricSample[],
  w: Worker,
  nowMs: number = Date.now(),
): WorkerMetricSample[] {
  if (!w.online) return samples;
  if (!w.load && !w.mem_pressure && !w.disk?.total && !w.used_mib) {
    return samples;
  }
  const sample: WorkerMetricSample = {
    at: new Date(nowMs).toISOString(),
    mem_total_mib: w.mem_mib,
    ...(w.load ? { load: w.load } : {}),
    ...(w.mem_pressure ? { mem_pressure: w.mem_pressure } : {}),
    ...(w.used_mib !== undefined ? { mem_used_mib: w.used_mib } : {}),
    ...(w.disk ? { disk: w.disk } : {}),
  };
  return trimMetricWindow([...samples, sample], nowMs);
}

const SPARK_BARS = "▁▂▃▄▅▆▇█";

/**
 * One-row block sparkline (the ▁▂▃▄▅▆▇█ ramp used by ascii.rest/sparkline).
 * Values are scaled 0..max(maxFloor, peak), or, when minSpan is given, to the
 * observed min..max widened to at least minSpan around its midpoint (so a flat
 * series sits mid-height and slow drift still shows). When there are more samples than
 * columns each column shows the peak of its bucket, and fewer samples fill the
 * right-hand columns so the newest sample is always at the right edge.
 */
export function sparklineBars(values: number[], columns: number, maxFloor = 1, minSpan?: number): string {
  const cols = Math.floor(columns);
  if (values.length === 0 || cols <= 0) return "";
  let lo = 0;
  let maxVal = maxFloor;
  if (minSpan !== undefined) {
    const finite = values.filter(Number.isFinite);
    if (finite.length === 0) return "▁".repeat(cols);
    lo = Math.min(...finite);
    maxVal = Math.max(...finite);
    if (maxVal - lo < minSpan) {
      const mid = (lo + maxVal) / 2;
      lo = mid - minSpan / 2;
      maxVal = mid + minSpan / 2;
    }
  } else {
    for (const v of values) {
      if (Number.isFinite(v) && v > maxVal) maxVal = v;
    }
  }
  const span = maxVal - lo;
  const shown = Math.min(cols, values.length);
  let out = " ".repeat(cols - shown);
  for (let c = 0; c < shown; c++) {
    const from = Math.floor((c * values.length) / shown);
    const to = Math.max(from + 1, Math.floor(((c + 1) * values.length) / shown));
    let peak = lo;
    for (let i = from; i < to; i++) {
      const v = values[i] ?? 0;
      if (Number.isFinite(v) && v > peak) peak = v;
    }
    const level = Math.round(((peak - lo) / span) * (SPARK_BARS.length - 1));
    out += SPARK_BARS.charAt(Math.max(0, Math.min(SPARK_BARS.length - 1, level)));
  }
  return out;
}
