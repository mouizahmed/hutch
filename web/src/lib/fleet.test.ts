import assert from "node:assert/strict";
import { test } from "node:test";
import type { Box, OperationInfo, SSEEvent, Worker } from "./api.ts";
import { applyBoxEvent, applyOperationEvent, applyWorkerEvent, boxesToCome, consoleAfterHandover, describeEvent, templateOperation } from "./fleet.ts";

const worker = (id: string, extra: Partial<Worker> = {}): Worker => ({
  id,
  name: id,
  cpus: 4,
  mem_mib: 8192,
  online: true,
  ...extra,
});

test("a worker event for a removed machine drops it", () => {
  const ev: SSEEvent = { type: "worker_removed", id: "b" };
  assert.deepEqual(
    applyWorkerEvent([worker("a"), worker("b")], ev).map((w) => w.id),
    ["a"],
  );
});

test("after a handover the console stays on its origin or moves to the new lead's", () => {
  const here = "http://hutch.tail1234.ts.net:7420";
  assert.deepEqual(consoleAfterHandover("http://hutch.tail1234.ts.net:7420/", here), { where: "here" });
  assert.deepEqual(consoleAfterHandover("http://10.0.0.5:7420/", here), { where: "away", url: "http://10.0.0.5:7420/" });
  assert.deepEqual(consoleAfterHandover("", here), { where: "none" });
});

test("running operations follow their events, and an environment finds its own", () => {
  const op = (id: string, extra: Partial<OperationInfo> = {}): OperationInfo => ({ id, kind: "template_box", box: "app-template", environment: "env_app", state: "running", started: "", ...extra });
  const ev = (operation: OperationInfo): SSEEvent => ({ type: "operation", operation });
  let ops = applyOperationEvent([], ev(op("a")));
  ops = applyOperationEvent(ops, ev(op("a")));
  ops = applyOperationEvent(ops, ev(op("b", { kind: "move", box: "work", environment: "" })));
  assert.deepEqual(ops.map((o) => o.id), ["a", "b"]);
  assert.equal(templateOperation(ops, "env_app")?.title, "Booting template box");
  assert.equal(templateOperation(ops, "env_other"), null);
  ops = applyOperationEvent(ops, ev(op("a", { state: "done" })));
  assert.equal(templateOperation(ops, "env_app"), null);
  assert.deepEqual(ops.map((o) => o.id), ["b"]);
});

test("a template box stays out of the list, and its open terminal keeps every thread", () => {
  const thread = (n: number) => ({ box: "app-template", n, title: "bash" });
  const box = { id: "app-template", kind: "template", state: "running", threads: [thread(1)] } as Box;
  const added = { type: "thread", thread: thread(2) } as SSEEvent;
  assert.deepEqual(applyBoxEvent([], added), []);
  assert.deepEqual(applyBoxEvent([], { type: "box", box }), []);
  let open = applyBoxEvent([box], added);
  open = applyBoxEvent(open, { type: "box", box: { ...box, state: "asleep", threads: undefined } as unknown as Box });
  assert.deepEqual(open.map((b) => [b.state, b.threads?.map((t) => t.n)]), [["asleep", [1, 2]]]);
});

test("the events page shows what a box create waits for", () => {
  const operation = { id: "op-1", kind: "fork", box: "queued", state: "running", started: "", waiting: "waiting for room" } as const;
  assert.equal(describeEvent({ type: "operation", operation }).detail, "fork waiting for room");
  assert.equal(describeEvent({ type: "operation", operation: { ...operation, waiting: "" } }).detail, "fork running");
});

test("boxesToCome lists a create until its box is listed", () => {
  const op = (id: string, kind: string, box?: string) => ({ id, kind, state: "running", started: "", ...(box ? { box } : {}) }) as OperationInfo;
  const box = (id: string, creating?: "setup") => ({ id, ...(creating ? { creating } : {}) }) as Box;
  const names = (ops: OperationInfo[], boxes: Box[]) => boxesToCome(ops, boxes).map((b) => b.name);

  assert.deepEqual(names([op("1", "fork", "a"), op("2", "template_build", "t")], []), ["a"]);
  assert.equal(boxesToCome([{ ...op("1", "boot", "a"), waiting: "waiting for room" }], [])[0]?.waiting, "waiting for room");
  assert.deepEqual(names([op("1", "fork", "a")], [box("a", "setup")]), []);
  assert.deepEqual(names([op("1", "fork")], [box("old")]), [""]);
  assert.deepEqual(names([op("1", "fork"), op("2", "fork", "a")], [box("quiet-fox", "setup")]), ["a"]);
});
