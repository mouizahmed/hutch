import assert from "node:assert/strict";
import { test } from "node:test";
import type { Snapshot } from "./api.ts";
import { environmentHolds, filterSnapshots, NONE, snapshotGoes, snapshotSize } from "./snapshots.ts";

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

test("deleting says what goes, by where the snapshot is now", () => {
  assert.match(snapshotGoes(snap("a")), /5 MiB.* on m1; it has no copy in the bucket\./);
  assert.match(snapshotGoes(snap("a", { in_bucket: true })), /on m1 and its copy in the bucket\./);
  assert.equal(snapshotSize(1536 * 1024 ** 2), "1.5 GiB");
});

test("an environment that can't be deleted says which snapshots hold it", () => {
  assert.deepEqual(environmentHolds(0, []), []);
  assert.deepEqual(environmentHolds(1, [snap("a")]), ["It still has a box. Delete it first.", "It still has a snapshot: a. Delete it first."]);
  assert.deepEqual(environmentHolds(0, [snap("a"), snap("b")]), ["It still has snapshots: a, b. Delete them first."]);
});
