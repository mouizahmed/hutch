import assert from "node:assert/strict";
import { test } from "node:test";
import type { OperationInfo, SSEEvent, Worker } from "./api.ts";
import { applyOperationEvent, applyWorkerEvent, consoleAfterHandover, liveWorkers, templateOperation } from "./fleet.ts";

const worker = (id: string, extra: Partial<Worker> = {}): Worker => ({
  id,
  name: id,
  cpus: 4,
  mem_mib: 8192,
  online: true,
  ...extra,
});

test("liveWorkers drops removed machines", () => {
  const list = [worker("a"), worker("b", { gone: true, online: false }), worker("c")];
  assert.deepEqual(
    liveWorkers(list).map((w) => w.id),
    ["a", "c"],
  );
});

test("a worker event for a removed machine drops it", () => {
  const ev: SSEEvent = { type: "worker", worker: worker("b", { gone: true }) };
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
  const op = (id: string, extra: Partial<OperationInfo> = {}): OperationInfo => ({ id, kind: "template_box", box: "app-template", state: "running", started: "", ...extra });
  const ev = (operation: OperationInfo): SSEEvent => ({ type: "operation", operation });
  let ops = applyOperationEvent([], ev(op("a")));
  ops = applyOperationEvent(ops, ev(op("a")));
  ops = applyOperationEvent(ops, ev(op("b", { kind: "move", box: "work" })));
  assert.deepEqual(ops.map((o) => o.id), ["a", "b"]);
  assert.equal(templateOperation(ops, "app")?.title, "Booting template box");
  assert.equal(templateOperation(ops, "work"), null);
  ops = applyOperationEvent(ops, ev(op("a", { state: "done" })));
  assert.equal(templateOperation(ops, "app"), null);
  assert.deepEqual(ops.map((o) => o.id), ["b"]);
});
