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

/** What deleting a snapshot takes with it. */
export function snapshotGoes(s: Snapshot): string {
  const bucket = s.in_bucket ? " and its copy in the bucket" : "; it has no copy in the bucket";
  return `Deletes its files (${snapshotSize(s.size_bytes)}, some of which other disks may share) on ${s.machine}${bucket}. Boxes started from it stay, and so does the box it was saved from.`;
}

/** Why an environment can't be deleted yet, a sentence for each reason. */
export function environmentHolds(boxes: number, snapshots: Snapshot[]): string[] {
  const out: string[] = [];
  if (boxes > 0) out.push(boxes === 1 ? "It still has a box. Delete it first." : `It still has ${boxes} boxes. Delete them first.`);
  if (snapshots.length > 0) {
    const names = snapshots.map((s) => s.name).join(", ");
    out.push(`It still has ${snapshots.length === 1 ? "a snapshot" : "snapshots"}: ${names}. Delete ${snapshots.length === 1 ? "it" : "them"} first.`);
  }
  return out;
}
