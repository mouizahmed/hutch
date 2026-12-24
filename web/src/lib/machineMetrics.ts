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

export function sparklinePoints(
  values: number[],
  width: number,
  height: number,
  maxFloor = 1,
): string {
  if (values.length === 0 || width <= 0 || height <= 0) return "";
  const pad = 2;
  const innerH = Math.max(1, height - pad * 2);
  let maxVal = maxFloor;
  for (const v of values) {
    if (Number.isFinite(v) && v > maxVal) maxVal = v;
  }
  const yFor = (v: number) => {
    const clamped = Math.max(0, Number.isFinite(v) ? v : 0);
    return +(pad + innerH - (clamped / maxVal) * innerH).toFixed(1);
  };
  if (values.length === 1) {
    const y = yFor(values[0] ?? 0);
    return `0,${y} ${width},${y}`;
  }
  return values
    .map((v, i) => {
      const x = +((i / (values.length - 1)) * width).toFixed(1);
      return `${x},${yFor(v)}`;
    })
    .join(" ");
}
