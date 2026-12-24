import assert from "node:assert/strict";
import { test } from "node:test";
import type { Worker, WorkerMetricSample } from "./api.ts";
import { appendWorkerSample, diskUsedPercent, sparklinePoints, trimMetricWindow } from "./machineMetrics.ts";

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

test("sparklinePoints scales single and multi-point series", () => {
  assert.equal(sparklinePoints([], 100, 24), "");
  assert.equal(sparklinePoints([0.5], 100, 24, 1), "0,12 100,12");
  const pts = sparklinePoints([0, 2, 4], 100, 24, 1);
  assert.equal(pts, "0,22 50,12 100,2");
});
