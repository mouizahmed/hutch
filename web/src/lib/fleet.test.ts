import assert from "node:assert/strict";
import { test } from "node:test";
import type { SSEEvent, Worker } from "./api.ts";
import { applyWorkerEvent, consoleAfterHandover, liveWorkers } from "./fleet.ts";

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
