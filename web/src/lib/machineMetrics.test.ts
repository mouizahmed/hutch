import assert from "node:assert/strict";
import { test } from "node:test";
import type { WorkerMetricSample } from "./api.ts";
import { sparklinePoints, trimMetricWindow } from "./machineMetrics.ts";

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

test("sparklinePoints scales single and multi-point series", () => {
  assert.equal(sparklinePoints([], 100, 24), "");
  assert.equal(sparklinePoints([0.5], 100, 24, 1), "0,12 100,12");
  const pts = sparklinePoints([0, 2, 4], 100, 24, 1);
  assert.equal(pts, "0,22 50,12 100,2");
});
