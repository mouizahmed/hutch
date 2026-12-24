import assert from "node:assert/strict";
import { test } from "node:test";
import {
  filterEffectiveSettings,
  formatWithheldValue,
  isMachineOverrideSetting,
  partitionMachineOverrides,
  settingLayerLabel,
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

test("filterEffectiveSettings distinguishes per-machine overrides and filters rows", () => {
  const sample = [
    { key: "size.cpu", value: 4, display: "4", layer: "default", source: "default" },
    { key: "placement.order", value: "spread", display: "spread", layer: "machine", source: "machine config" },
    {
      key: "machine.memory_margin",
      value: "25%",
      display: "25%",
      layer: "machine",
      source: "alpha's machine config",
    },
    { key: "default_agent", value: "codex", display: "codex", layer: "user", source: "user config" },
    {
      key: "autonomy",
      value: "ask",
      display: "ask",
      layer: "environment",
      source: ".hutch/hutch.toml",
      withheld: "full",
    },
  ];

  const sharedMachine = sample[1];
  const machineOverride = sample[2];
  assert.ok(sharedMachine && machineOverride);
  assert.equal(isMachineOverrideSetting(sharedMachine), false);
  assert.equal(isMachineOverrideSetting(machineOverride), true);
  assert.equal(settingLayerLabel(sharedMachine), "machine");
  assert.equal(settingLayerLabel(machineOverride), "machine override");

  assert.deepEqual(
    filterEffectiveSettings(sample, "", "non-default").map((s) => s.key),
    ["placement.order", "machine.memory_margin", "default_agent", "autonomy"],
  );
  assert.deepEqual(
    filterEffectiveSettings(sample, "", "machine-override").map((s) => s.key),
    ["machine.memory_margin"],
  );
  assert.deepEqual(
    filterEffectiveSettings(sample, "alpha", "all").map((s) => s.key),
    ["machine.memory_margin"],
  );
  assert.deepEqual(
    filterEffectiveSettings(sample, "codex", "user").map((s) => s.key),
    ["default_agent"],
  );

  assert.equal(formatWithheldValue("full"), "full");
  assert.equal(formatWithheldValue(["gh", "claude"]), "gh, claude");
  assert.equal(formatWithheldValue(undefined), "");
});
