import assert from "node:assert/strict";
import { test } from "node:test";
import type { Worker, WorkerMetricSample } from "./api.ts";
import { appendWorkerSample, diskUsedPercent, sparklineBars, trimMetricWindow } from "./machineMetrics.ts";

test("diskUsedPercent prefers used_pct and falls back to total/free", () => {
  assert.equal(diskUsedPercent({ total: 100, free: 40, used_pct: 61.5 }), 61.5);
  assert.equal(diskUsedPercent({ total: 200, free: 50 }), 75);
  assert.equal(diskUsedPercent(undefined), 0);
});

test("trimMetricWindow keeps 1 hour of samples", () => {
  const base = Date.UTC(2026, 11, 13, 12, 0, 0);
  const samples: WorkerMetricSample[] = [
    { at: new Date(base - 65 * 60_000).toISOString() },
    { at: new Date(base - 30 * 60_000).toISOString() },
    { at: new Date(base).toISOString() },
  ];
  const kept = trimMetricWindow(samples, base);
  assert.equal(kept.length, 2);
  assert.equal(kept[0]?.at, samples[1]?.at);
});

test("appendWorkerSample appends live worker metrics", () => {
  const now = Date.UTC(2026, 11, 13, 12, 0, 0);
  const w: Worker = {
    id: "w1",
    name: "vps1",
    cpus: 4,
    mem_mib: 8192,
    used_mib: 2048,
    online: true,
    load: { load1: 1.5, load5: 1.0, load15: 0.7 },
    mem_pressure: { some_avg10: 4.2, full_avg10: 0.5 },
    disk: { total: 100, free: 60, used: 40, used_pct: 40 },
  };
  const next = appendWorkerSample([], w, now);
  assert.equal(next.length, 1);
  const [first] = next;
  assert.ok(first);
  assert.equal(first.load?.load1, 1.5);
  assert.equal(first.mem_pressure?.some_avg10, 4.2);
});

test("sparklineBars scales values onto block characters", () => {
  assert.equal(sparklineBars([], 8), "");
  assert.equal(sparklineBars([1], 0), "");
  assert.equal(sparklineBars([0, 0.5, 1], 3, 1), "▁▅█");
  assert.equal(sparklineBars([0, 2, 4], 3, 1), "▁▅█");
  assert.equal(sparklineBars([Number.NaN, -1], 2, 1), "▁▁");
});

test("sparklineBars right-aligns short series and keeps bucket peaks", () => {
  assert.equal(sparklineBars([1, 1], 4, 1), "  ██");
  assert.equal(sparklineBars([0, 1, 0, 0, 0, 1], 2, 1), "██");
  assert.equal(sparklineBars([0, 0, 0, 1], 2, 1), "▁█");
});

test("sparklineBars with minSpan autoscales and centres a flat series", () => {
  assert.equal(sparklineBars([39, 39, 39], 3, 100, 5), "▅▅▅");
  assert.equal(sparklineBars([39, 40, 41, 44], 4, 100, 5), "▁▂▄█");
  assert.equal(sparklineBars([Number.NaN], 2, 100, 5), "▁▁");
});
