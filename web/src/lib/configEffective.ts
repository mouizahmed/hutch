import type { ConfigDoc, ConfigSetting, Worker } from "./api";

export function isMachineOverrideSetting(s: ConfigSetting): boolean {
  return s.layer === "machine" && Boolean(s.source && s.source !== "machine config");
}

/** A value as its text box holds it, which the server reads back. */
export function settingText(v: unknown): string {
  if (Array.isArray(v)) return v.map((x) => settingText(x)).join(", ");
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

export interface SettingTarget {
  layer: "user" | "machine";
  /** The one machine's own config to write, over every machine's. */
  on?: string | undefined;
}

/** Where a change to a setting goes; null when only an environment's recipe can
 * make it, or does already. machine is the one the page shows, "" for none. */
export function saveTarget(s: ConfigSetting, machine: string): SettingTarget | null {
  const layers = s.schema?.layers ?? [];
  const user = layers.includes("user");
  const shared = layers.includes("machine");
  if (s.layer === "environment" || (!user && !shared)) return null;
  const own = !!machine && !!s.schema?.per_machine;
  if (shared && (own || s.layer === "machine" || !user)) return { layer: "machine", on: own ? machine : undefined };
  return { layer: "user" };
}

/** Where Reset removes a changed setting from: the layer it comes from. */
export function resetTarget(s: ConfigSetting, machine: string): SettingTarget | null {
  if (s.layer === "user") return { layer: "user" };
  if (s.layer !== "machine") return null;
  return { layer: "machine", on: isMachineOverrideSetting(s) ? machine : undefined };
}

/** The settings that match, by section, each with its internal ones apart and how many of both are changed. */
export function groupSettings(settings: readonly ConfigSetting[], query: string, changedOnly: boolean) {
  const q = query.trim().toLowerCase();
  const sections = new Map<string, { title: string; rows: ConfigSetting[]; internal: ConfigSetting[]; changed: number }>();
  for (const s of settings) {
    if (changedOnly && s.layer === "default") continue;
    if (q && !`${s.key} ${s.schema?.doc ?? ""} ${settingText(s.value)}`.toLowerCase().includes(q)) continue;
    const title = s.schema?.section ?? "";
    const section = sections.get(title) ?? { title, rows: [], internal: [], changed: 0 };
    sections.set(title, section);
    if (s.layer !== "default") section.changed++;
    (s.schema?.internal ? section.internal : section.rows).push(s);
  }
  return [...sections.values()];
}

/** What an environment asked for and didn't get, one setting to a part; "" when nothing was withheld. */
export function withheldSummary(withheld?: { key: string; display: string; withheld?: unknown }[]): string {
  return (withheld ?? []).map((s) => `${s.key} ${settingText(s.withheld)} (got ${s.display})`).join("; ");
}
