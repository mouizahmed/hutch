import assert from "node:assert/strict";
import { test } from "node:test";
import { elapsed, logSpans, logSteps } from "./oplog.ts";

test("output is split into steps, wherever the chunks break", () => {
  const chunks = [
    { text: "Replacing the box.\n\n=", at: 1 },
    { text: "=> boot app (2 vCPU)\n\n==> cl", at: 2 },
    { text: "one https://x\nCloning\n", at: 3 },
    { text: "\n==> on-create.sh (as dev)\n", at: 4 },
  ];
  assert.deepEqual(logSteps(chunks), [
    { title: "", body: "Replacing the box." },
    { title: "boot app (2 vCPU)", body: "", at: 1 },
    { title: "clone https://x", body: "Cloning", at: 2 },
    { title: "on-create.sh (as dev)", body: "", at: 4 },
  ]);
  assert.deepEqual(logSteps([]), []);
  assert.deepEqual(logSteps([{ text: "moving\n" }]), [{ title: "", body: "moving" }]);
  assert.equal(logSteps([{ text: "==> old\n" }])[0]?.at, undefined);
});

test("an installer's own headings stay in its output", () => {
  const steps = logSteps([{ text: "\n==> install codex\n" }, { text: "==> Detected Linux\n==> Downloading" }, { text: "\n==> install pi\n" }]);
  assert.deepEqual(steps.map((s) => [s.title, s.body]), [["install codex", "==> Detected Linux\n==> Downloading"], ["install pi", ""]]);
});

test("a line redrawn in place shows once", () => {
  assert.equal(logSteps([{ text: "==> get\n10%\r50%\r100%\r\ndone ==> not a step\n" }])[0]?.body, "100%\ndone ==> not a step");
});

test("colours are kept and other escapes dropped", () => {
  assert.deepEqual(logSpans("a\x1b[1;32mok\x1b[0m\x1b[2K b\x1b[91m!\x1b[39m."), [
    { text: "a" },
    { text: "ok", bold: true, color: "green" },
    { text: " b" },
    { text: "!", color: "brightRed" },
    { text: ".", color: undefined },
  ]);
  assert.deepEqual(logSpans("\x1b[38;5;1mr\x1b[38;2;1;31;3mx\x1b]0;title\x07y"), [
    { text: "r", color: "red" },
    { text: "x", color: undefined },
    { text: "y", color: undefined },
  ]);
});

test("elapsed time", () => {
  assert.equal(elapsed(-5), "0s");
  assert.equal(elapsed(42_900), "42s");
  assert.equal(elapsed(185_000), "3m 05s");
});
