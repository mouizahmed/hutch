import assert from "node:assert/strict";
import { test } from "node:test";
import { modalKeyDown, openModal } from "./modals.ts";

const key = (k: string) => {
  const e = { key: k, stopped: false, stopPropagation() { e.stopped = true; }, preventDefault() {} };
  return e;
};

test("Escape closes the newest open modal, then the one under it", () => {
  const closed: string[] = [];
  const closeA = openModal(() => closed.push("a"));
  const closeB = openModal(() => closed.push("b"));

  modalKeyDown(key("Enter"));
  assert.deepEqual(closed, []);

  const e = key("Escape");
  modalKeyDown(e);
  assert.deepEqual(closed, ["b"]);
  assert.ok(e.stopped, "Escape stops at the modal");
  closeB(); // the modal unmounts

  modalKeyDown(key("Escape"));
  assert.deepEqual(closed, ["b", "a"]);
  closeA();

  const none = key("Escape");
  modalKeyDown(none);
  assert.equal(none.stopped, false, "with no modal open, Escape goes on to the page");
});
