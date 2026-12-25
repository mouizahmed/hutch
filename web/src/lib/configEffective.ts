import type { ConfigDoc, ConfigSetting, Worker } from "./api";

export type EffectiveLayerFilter =
  | "all"
  | "non-default"
  | "default"
  | "machine"
  | "machine-override"
  | "user"
  | "environment";

export function isMachineOverrideSetting(s: ConfigSetting): boolean {
  return s.layer === "machine" && Boolean(s.source && s.source !== "machine config");
}

export function settingLayerLabel(s: ConfigSetting): string {
  if (isMachineOverrideSetting(s)) return "machine override";
  return s.layer;
}

export function formatWithheldValue(v: unknown): string {
  if (Array.isArray(v)) return v.map((x) => formatWithheldValue(x)).join(", ");
  if (v === null || v === undefined) return "";
  if (typeof v === "string" || typeof v === "number" || typeof v === "boolean") {
    return String(v);
  }
  return JSON.stringify(v);
}

export function partitionMachineOverrides(
  workers: Pick<Worker, "name">[],
  on: Record<string, ConfigDoc> | undefined,
  started: readonly string[],
): {
  withOverride: string[];
  withoutOverride: string[];
  allMachines: string[];
} {
  const startedSet = new Set(started);
  const allSet = new Set<string>();
  for (const w of workers) {
    if (w.name) allSet.add(w.name);
  }
  for (const name of Object.keys(on ?? {})) {
    if (name) allSet.add(name);
  }
  for (const name of started) {
    if (name) allSet.add(name);
  }

  const allMachines = Array.from(allSet).sort();
  const withOverride: string[] = [];
  const withoutOverride: string[] = [];
  for (const name of allMachines) {
    const doc = on?.[name];
    const hasContent = Boolean(doc?.content.trim());
    if (hasContent || startedSet.has(name)) {
      withOverride.push(name);
    } else {
      withoutOverride.push(name);
    }
  }
  return { withOverride, withoutOverride, allMachines };
}

export function filterEffectiveSettings(
  settings: readonly ConfigSetting[],
  query: string,
  layerFilter: EffectiveLayerFilter = "all",
): ConfigSetting[] {
  const q = query.trim().toLowerCase();
  return settings.filter((s) => {
    if (layerFilter === "non-default" && s.layer === "default") return false;
    if (layerFilter === "default" && s.layer !== "default") return false;
    if (layerFilter === "machine" && (s.layer !== "machine" || isMachineOverrideSetting(s))) return false;
    if (layerFilter === "machine-override" && !isMachineOverrideSetting(s)) return false;
    if (layerFilter === "user" && s.layer !== "user") return false;
    if (layerFilter === "environment" && s.layer !== "environment") return false;
    if (!q) return true;
    const haystack = `${s.key} ${s.display} ${settingLayerLabel(s)} ${s.source ?? ""}`.toLowerCase();
    return haystack.includes(q);
  });
}

/** What an environment asked for and didn't get, one setting to a part; "" when nothing was withheld. */
export function withheldSummary(withheld?: { key: string; display: string; withheld?: unknown }[]): string {
  return (withheld ?? []).map((s) => `${s.key} ${formatWithheldValue(s.withheld)} (got ${s.display})`).join("; ");
}
