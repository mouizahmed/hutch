import assert from "node:assert/strict";
import { test } from "node:test";
import type { BoxState, ThreadState } from "./api.ts";
import { boxStateDot, threadStateDot } from "./states.ts";

test("each box state has its colour: archived rests, only failed and crashed are errors", () => {
  const want: Record<BoxState, string> = {
    running: "bg-ok-dot",
    asleep: "bg-sleep",
    archived: "bg-sleep",
    failed: "bg-err",
    crashed: "bg-err",
  };
  for (const [state, dot] of Object.entries(want)) {
    assert.equal(boxStateDot(state as BoxState), dot, state);
  }
});

test("each thread state has its colour: verifying works, no state is idle", () => {
  const want: Record<ThreadState, string> = {
    working: "bg-warn-dot animate-working",
    verifying: "bg-warn-dot animate-working",
    waiting: "bg-accent",
    exited: "bg-ink-3",
  };
  for (const [state, dot] of Object.entries(want)) {
    assert.equal(threadStateDot(state as ThreadState), dot, state);
  }
  assert.equal(threadStateDot(undefined), "bg-ink-3");
});
