import type { Box, BoxState, ThreadState } from "./api.ts";

export function boxStateDot(state: BoxState): string {
  switch (state) {
    case "running":
      return "bg-ok-dot";
    case "asleep":
    case "archived":
      return "bg-sleep";
    case "failed":
    case "crashed":
      return "bg-err";
  }
}

export const shortDate = (at: string) => new Date(at).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });

/** Box.keep_awake in words. */
export const keptAwake = (v: string) => (v === "on" ? "kept awake until turned off" : `kept awake until ${shortDate(v)}`);

/** The dot colour for a thread's state; no state is idle. */
export function threadStateDot(state: ThreadState | undefined): string {
  switch (state) {
    case "working":
    case "verifying":
      return "bg-warn-dot animate-working";
    case "waiting":
      return "bg-accent";
    case "exited":
    case undefined:
      return "bg-ink-3";
  }
}

export const count = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/** What a box has that's on no remote, like "3 files changed, 2 commits not pushed"; "" when there's nothing. */
export const unsavedWork = (b: Pick<Box, "changes" | "unpushed">) =>
  [b.changes && `${count(b.changes, "file")} changed`, b.unpushed && `${count(b.unpushed, "commit")} not pushed`].filter(Boolean).join(", ");
