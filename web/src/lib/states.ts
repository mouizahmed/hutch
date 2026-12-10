import type { BoxState, ThreadState } from "./api.ts";

/** The dot colour for a box's state: running, resting, or in trouble. */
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
