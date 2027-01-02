import assert from "node:assert/strict";
import { test } from "node:test";
import type { Run } from "./api.ts";
import { conversations, conversationSteps, forgetCommands, runSteps, savedCommandsKey, toolLabel } from "./run.ts";

const command = "/bin/bash -lc 'ls && cat a.txt'";

test("a tool call and its result are one step, with its command and output", () => {
  // What Codex sends: the call twice, then its result, among events about itself.
  const steps = runSteps([
    { type: "prompt", text: "look" },
    { type: "stderr", text: "Reading additional input from stdin.\n" },
    { type: "session", session_id: "s1" },
    { type: "text" },
    { type: "text", text: "I'll look." },
    { type: "tool_use", tool_name: "command_execution", tool_id: "item_2", tool_input: { command } },
    { type: "tool_use", tool_name: "command_execution", tool_id: "item_2", tool_input: { command } },
    { type: "tool_result", tool_name: "command_execution", tool_id: "item_2", tool_output: "a.txt\nhi", exit_code: 0 },
    { type: "result", usage: { input_tokens: 10, output_tokens: 2 } },
    { type: "exit", exit_code: 0 },
  ]);
  assert.deepEqual(steps, [
    { kind: "prompt", text: "look" },
    { kind: "text", text: "I'll look." },
    { kind: "tool", id: "item_2", label: "ls && cat a.txt", input: "ls && cat a.txt", output: "a.txt\nhi", state: "done" },
    { kind: "end", tokensIn: 10, tokensOut: 2, cost: 0 },
  ]);
});

test("the next run's tool IDs are its own", () => {
  const run = (out: string) => [
    { type: "prompt", text: "go" },
    { type: "tool_use", tool_name: "Read", tool_id: "1", tool_input: { file_path: "a.go" } },
    { type: "tool_result", tool_id: "1", tool_output: out },
  ];
  assert.deepEqual(
    runSteps([...run("one"), ...run("two")]).flatMap((s) => (s.kind === "tool" ? [s.output] : [])),
    ["one", "two"],
  );
});

test("a result's text shows only when nothing else was said, and steps' usage adds up", () => {
  const usage = { input_tokens: 5, output_tokens: 1, cost_usd: 0.5 };
  assert.deepEqual(runSteps([{ type: "result", text: "Done", usage }, { type: "result", text: "Done", usage }]), [
    { kind: "text", text: "Done" },
    { kind: "end", tokensIn: 10, tokensOut: 2, cost: 1 },
  ]);
});

test("a failed run says why once", () => {
  assert.deepEqual(runSteps([{ type: "stderr", text: "no login\n" }, { type: "exit", exit_code: 1 }]), [{ kind: "error", text: "no login" }]);
  assert.deepEqual(runSteps([{ type: "error", text: "refused" }, { type: "exit", exit_code: 1 }]), [{ kind: "error", text: "refused" }]);
});

test("a run that's over leaves no call running", () => {
  const call = { type: "tool_use", tool_name: "Bash", tool_id: "1", tool_input: { command: "sleep 9" } };
  const states = (end: string) => runSteps([call, { type: end, text: "Stopped" }]).flatMap((s) => (s.kind === "tool" ? [s.state] : []));
  assert.deepEqual(states("text"), ["running"]);
  assert.deepEqual(states("stopped"), ["stopped"]);
  assert.deepEqual(states("exit"), ["stopped"]);
});

test("a tool call is named by what it's about", () => {
  assert.equal(toolLabel("Read", { file_path: "src/app.ts" }), "Read src/app.ts");
  assert.equal(toolLabel("file_change", [{ path: "a" }]), "file change");
  assert.equal(toolLabel("command_execution", { command: "/bin/bash -lc ls" }), "ls");
  assert.equal(toolLabel("command_execution", { command: `/bin/bash -lc "echo 'x'"` }), "echo 'x'");
  assert.equal(toolLabel("command_execution", { command: "/bin/bash -lc 'echo '\\''x'\\'''" }), "/bin/bash -lc 'echo '\\''x'\\'''");
});

const run = (id: string, conversation: string, more: Partial<Run> = {}): Run => ({ id, conversation, box: "b", agent: "claude", prompt: id, state: "done", started: "", ...more });

test("replies are in the conversation they continue, the last used first", () => {
  const list = [run("a2", "a"), run("b", "b"), run("a", "a")];
  assert.deepEqual(conversations(list).map((c) => c.map((r) => r.id)), [["a", "a2"], ["b"]]);
});

test("a conversation shows how each run ended", () => {
  const call = { type: "tool_use", tool_name: "Bash", tool_id: "1", tool_input: { command: "sleep 9" } };
  const cut = (state: Run["state"]) => conversationSteps([run("a", "a", { state })], { a: [call] }).flatMap((s) => (s.kind === "tool" ? [s.state] : []));
  assert.deepEqual([cut("running"), cut("failed")], [["running"], ["stopped"]]);
  const steps = conversationSteps([run("a", "a", { state: "failed", error: "hutchd restarted while it ran" }), run("a2", "a", { state: "stopped" })], { a: [{ type: "text", text: "hi" }] });
  assert.deepEqual(steps, [
    { kind: "prompt", text: "a" },
    { kind: "text", text: "hi" },
    { kind: "error", text: "hutchd restarted while it ran" },
    { kind: "prompt", text: "a2" },
    { kind: "note", text: "Stopped." },
  ]);
  const own = conversationSteps([run("a", "a", { state: "failed", error: "exit 1" })], { a: [{ type: "error", text: "no login" }] });
  assert.deepEqual(own.slice(1), [{ kind: "error", text: "no login" }]);
});

test("a prompt shows the names of the files attached to it", () => {
  const steps = conversationSteps([run("a", "a", { attachments: ["/home/dev/.hutch/attachments/x/shot.png", "/workspace/b"] })], {});
  assert.deepEqual(steps, [{ kind: "prompt", text: "a", files: ["shot.png", "b"] }]);
});

test("signing out forgets the command lines typed in boxes, and nothing else", () => {
  const stored: Record<string, string> = { [savedCommandsKey("dev")]: "[]", "hutch.console.theme": "dark" };
  Object.defineProperty(stored, "removeItem", { value: (k: string) => Reflect.deleteProperty(stored, k) });
  Object.defineProperty(globalThis, "localStorage", { value: stored, configurable: true });
  forgetCommands();
  assert.deepEqual(Object.keys(stored), ["hutch.console.theme"]);
});
