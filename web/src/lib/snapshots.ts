// Pure helpers for named snapshots. Only type imports, so node can test it.
import type { Snapshot } from "./api.ts";

/** The filter value for what has none. */
export const NONE = "-";

/** The snapshots of an environment: all for "", those in none for NONE. */
export function filterSnapshots(all: Snapshot[], environment: string): Snapshot[] {
  return environment ? all.filter((s) => (s.environment || NONE) === environment) : all;
}

export function snapshotSize(bytes: number): string {
  const mib = bytes / 1024 ** 2;
  return mib >= 1024 ? `${(mib / 1024).toFixed(1)} GiB` : `${Math.round(mib)} MiB`;
}
