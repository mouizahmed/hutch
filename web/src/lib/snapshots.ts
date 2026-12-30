// Pure helpers for named snapshots. Only type imports, so node can test it.
import type { Snapshot } from "./api.ts";

/** The filter value for what has none. */
export const NONE = "-";

/** The snapshots of an environment, all for "" and those in none for NONE, whose name or box has typed in it. */
export function filterSnapshots(all: Snapshot[], environment: string, typed = ""): Snapshot[] {
  const q = typed.trim().toLowerCase();
  return all.filter(
    (s) => (!environment || (s.environment || NONE) === environment) && (!q || [s.name, s.box].some((v) => v?.toLowerCase().includes(q))),
  );
}

export function snapshotSize(bytes: number): string {
  const mib = bytes / 1024 ** 2;
  return mib >= 1024 ? `${(mib / 1024).toFixed(1)} GiB` : `${Math.round(mib)} MiB`;
}
