import assert from "node:assert/strict";
import { test } from "node:test";
import type { Snapshot } from "./api.ts";
import { filterSnapshots, NONE, snapshotSize } from "./snapshots.ts";

const snap = (name: string, more: Partial<Snapshot> = {}): Snapshot => ({
  name,
  created: "2026-12-27T00:00:00Z",
  size_bytes: 5 << 20,
  vcpus: 1,
  mem_mib: 1024,
  machine: "m1",
  in_bucket: false,
  ...more,
});

test("the environment filter has everything, one environment, and none", () => {
  const all = [snap("a", { environment: "env_1" }), snap("b"), snap("c", { environment: "env_2" })];
  const names = (environment: string) => filterSnapshots(all, environment).map((s) => s.name);
  assert.deepEqual(names(""), ["a", "b", "c"]);
  assert.deepEqual(names("env_1"), ["a"]);
  assert.deepEqual(names(NONE), ["b"]);
});

test("the search matches a snapshot's name and its box", () => {
  const all = [snap("before-upgrade", { box: "warm-newt" }), snap("clean", { environment: "env_1", box: "calm-fox" }), snap("bare")];
  const names = (typed: string, environment = "") => filterSnapshots(all, environment, typed).map((s) => s.name);
  assert.deepEqual(names(" UPGRADE "), ["before-upgrade"]);
  assert.deepEqual(names("fox"), ["clean"]);
  assert.deepEqual(names("newt", "env_1"), []);
});

test("snapshot sizes use MiB and GiB", () => {
  assert.equal(snapshotSize(snap("a").size_bytes), "5 MiB");
  assert.equal(snapshotSize(1536 * 1024 ** 2), "1.5 GiB");
});
