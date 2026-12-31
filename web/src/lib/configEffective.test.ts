import assert from "node:assert/strict";
import { test } from "node:test";
import {
  groupSettings,
  partitionMachineOverrides,
  resetTarget,
  saveTarget,
  settingText,
} from "./configEffective.ts";

test("partitionMachineOverrides splits enrolled machines with and without overrides", () => {
  const res = partitionMachineOverrides(
    [{ name: "alpha" }, { name: "beta" }, { name: "gamma" }],
    {
      alpha: { version: 2, content: 'machine.memory_margin = "25%"\n' },
      beta: { version: 0, content: "" },
    },
    [],
  );
  assert.deepEqual(res.withOverride, ["alpha"]);
  assert.deepEqual(res.withoutOverride, ["beta", "gamma"]);
  assert.deepEqual(res.allMachines, ["alpha", "beta", "gamma"]);
});

test("partitionMachineOverrides includes started machines before first save", () => {
  const res = partitionMachineOverrides(
    [{ name: "alpha" }, { name: "beta" }],
    { alpha: { version: 0, content: "" }, beta: { version: 0, content: "" } },
    ["beta"],
  );
  assert.deepEqual(res.withOverride, ["beta"]);
  assert.deepEqual(res.withoutOverride, ["alpha"]);
});

const setting = (key: string, layer: string, layers: string[], more: Record<string, unknown> = {}, source = "") => ({
  key,
  value: "v",
  display: "v",
  layer,
  source,
  schema: { doc: `${key} doc`, type: "string" as const, layers, section: "S", ...more },
});

test("saveTarget writes the layer the schema allows, or none for the recipe's", () => {
  const both = ["machine", "user"];
  assert.deepEqual(saveTarget(setting("autonomy", "default", ["user", "environment"]), ""), { layer: "user" });
  assert.equal(saveTarget(setting("autonomy", "environment", ["user", "environment"]), ""), null);
  assert.equal(saveTarget(setting("disk.size", "default", ["environment"]), ""), null);
  assert.deepEqual(saveTarget(setting("limits.awake_boxes", "default", both), "alpha"), { layer: "user" });
  assert.deepEqual(saveTarget(setting("limits.awake_boxes", "machine", both), ""), { layer: "machine", on: undefined });
  assert.deepEqual(saveTarget(setting("gc.interval", "default", ["machine"]), "alpha"), { layer: "machine", on: undefined });
  const own = setting("api.hosts", "default", ["machine"], { per_machine: true });
  assert.deepEqual(saveTarget(own, "alpha"), { layer: "machine", on: "alpha" });
});

test("resetTarget removes from the layer the value comes from", () => {
  assert.equal(resetTarget(setting("a", "default", ["user"]), ""), null);
  assert.equal(resetTarget(setting("a", "environment", ["user"]), ""), null);
  assert.deepEqual(resetTarget(setting("a", "user", ["user"]), "alpha"), { layer: "user" });
  assert.deepEqual(resetTarget(setting("a", "machine", ["machine"], {}, "machine config"), "alpha"), { layer: "machine", on: undefined });
  assert.deepEqual(resetTarget(setting("a", "machine", ["machine"], {}, "alpha's machine config"), "alpha"), { layer: "machine", on: "alpha" });
});

test("groupSettings filters and keeps internal settings apart", () => {
  const list = [setting("a.one", "default", ["user"]), setting("a.two", "user", ["user"], { internal: true })];
  const [all] = groupSettings(list, "", false);
  assert.ok(all);
  assert.deepEqual(all.rows.map((s) => s.key), ["a.one"]);
  assert.deepEqual(all.internal.map((s) => s.key), ["a.two"]);
  assert.equal(all.changed, 1);
  assert.deepEqual(groupSettings(list, "", true).flatMap((s) => s.rows), []);
  assert.deepEqual(groupSettings(list, "ONE DOC", false).flatMap((s) => s.internal), []);
  assert.deepEqual(groupSettings(list, "nothing", false), []);
  assert.equal(settingText(["a", "b"]), "a, b");
  assert.equal(settingText(["gh", "claude"]), "gh, claude");
});
