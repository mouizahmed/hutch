import type { Box, OperationInfo, SSEEvent, Worker } from "./api";

/** applyBoxEvent is boxes after ev; the same array when ev doesn't change them. */
export function applyBoxEvent(boxes: Box[], ev: SSEEvent): Box[] {
  switch (ev.type) {
    case "box": {
      const nb = ev.box;
      const i = boxes.findIndex((b) => b.id === nb.id);
      if (i === -1) return nb.kind === "version" || nb.kind === "template" ? boxes : [nb, ...boxes];
      // Replace, not merge: hutchd leaves zero values out, so a count that fell
      // to 0 (changes, unpushed) only clears by dropping the old one. Threads
      // come as their own events.
      return boxes.map((b, j) => {
        const threads = nb.threads ?? b.threads;
        return j !== i ? b : threads ? { ...nb, threads } : nb;
      });
    }
    case "box_removed":
      return boxes.filter((b) => b.id !== ev.id);
    case "thread": {
      const th = ev.thread;
      return boxes.map((b) => {
        if (b.id !== th.box) return b;
        const list = b.threads ?? [];
        const i = list.findIndex((t) => t.n === th.n);
        return { ...b, threads: i === -1 ? [...list, th] : list.map((t, j) => (j === i ? th : t)) };
      });
    }
    case "thread_removed":
      return boxes.map((b) => (b.id === ev.id ? { ...b, threads: (b.threads ?? []).filter((t) => t.n !== ev.n) } : b));
    case "worker":
    case "worker_removed":
    case "alert":
    case "upgrade":
    case "machine_threshold":
    case "operation":
    case "synced":
      return boxes;
  }
}

/** applyWorkerEvent is workers after ev; the same array when ev doesn't change them. */
export function applyWorkerEvent(workers: Worker[], ev: SSEEvent): Worker[] {
  switch (ev.type) {
    case "worker": {
      const nw = ev.worker;
      const i = workers.findIndex((w) => w.id === nw.id);
      return i === -1 ? [...workers, nw] : workers.map((w, j) => (j === i ? nw : w));
    }
    case "worker_removed":
      return workers.filter((w) => w.id !== ev.id);
    case "box":
    case "box_removed":
    case "thread":
    case "thread_removed":
    case "alert":
    case "upgrade":
    case "machine_threshold":
    case "operation":
    case "synced":
      return workers;
  }
}

/** applyOperationEvent is the running operations after ev; the same array when ev doesn't change them. */
export function applyOperationEvent(ops: OperationInfo[], ev: SSEEvent): OperationInfo[] {
  if (ev.type !== "operation") return ops;
  const others = ops.filter((o) => o.id !== ev.operation.id);
  return ev.operation.state === "running" ? [...others, ev.operation] : others;
}

export interface BoxToCome {
  op: string;
  name: string;
  /** What it waits for, in hutchd's words. */
  waiting?: string | undefined;
}

/** boxesToCome are the running creates whose box isn't listed yet; the name is
 * "" for one hutchd is to name. */
export function boxesToCome(ops: OperationInfo[], boxes: Box[]): BoxToCome[] {
  const making = ops.filter((o) => ["boot", "create_boxes", "fork"].includes(o.kind) && !(o.box && boxes.some((b) => b.id === o.box)));
  const named = new Set(ops.map((o) => o.box));
  // A box that's listed as creating under a name no operation has is of one without.
  let listed = boxes.filter((b) => b.creating && !named.has(b.id)).length;
  return making.filter((o) => o.box || listed-- <= 0).map((o) => ({ op: o.id, name: o.box ?? "", waiting: o.waiting }));
}

const TEMPLATE_OPS: Partial<Record<string, string>> = {
  environment_create: "Setting up",
  template_box: "Booting template box",
  template_build: "Building template",
  template_publish: "Publishing template",
  template_doctor: "Checking template",
};

export function pastOperation(op: OperationInfo): { title: string; outcome: string; bad: boolean } {
  const title =
    { environment_create: "Setup", template_box: "Template box", template_build: "Build", template_publish: "Publish", template_doctor: "Doctor" }[op.kind] ?? op.kind;
  if (op.state !== "done") return { title, outcome: op.error && op.state === "failed" ? (op.error.split("\n")[0] ?? "") : op.state, bad: op.state !== "canceled" };
  const problems = op.result?.checks?.checks.filter((c) => c.status === "fail").length ?? 0;
  if (problems) return { title, outcome: `${problems} ${problems === 1 ? "problem" : "problems"}`, bad: true };
  return { title, outcome: op.result?.template ? `v${op.result.template.version}` : "passed", bad: false };
}

/** The operation running on an environment's template, and what to call it. */
export function templateOperation(ops: OperationInfo[], environment: string): { op: OperationInfo; title: string } | null {
  for (const op of ops) {
    const title = TEMPLATE_OPS[op.kind];
    if (title && op.environment === environment) return { op, title };
  }
  return null;
}

/** describeEvent is what the events page shows for ev. */
export function describeEvent(ev: SSEEvent): { type: string; subject: string; detail: string } {
  switch (ev.type) {
    case "box":
      return { type: ev.type, subject: ev.box.id, detail: `state=${ev.box.state}${ev.box.branch ? ` branch=${ev.box.branch}` : ""}` };
    case "thread":
    case "alert":
      return {
        type: ev.type,
        subject: ev.thread.box,
        detail: `#${ev.thread.n} ${ev.thread.title || ev.thread.agent || "thread"} (${ev.thread.state || "idle"})`,
      };
    case "worker":
      return { type: ev.type, subject: ev.worker.name, detail: `${ev.worker.name} online=${ev.worker.online}` };
    case "upgrade":
      return {
        type: ev.type,
        subject: ev.upgrade.machine || "fleet",
        detail: `${ev.upgrade.status} ${ev.upgrade.version}${ev.upgrade.detail ? `: ${ev.upgrade.detail}` : ""}`,
      };
    case "machine_threshold":
      return {
        type: ev.type,
        subject: ev.machine_threshold.machine || ev.machine_threshold.worker_id,
        detail: ev.machine_threshold.detail,
      };
    case "box_removed":
    case "thread_removed":
    case "worker_removed":
      return { type: ev.type, subject: ev.id, detail: ev.type };
    case "operation":
      return { type: ev.type, subject: ev.operation.box || ev.operation.id, detail: `${ev.operation.kind} ${ev.operation.waiting || ev.operation.progress || ev.operation.state}` };
    case "synced":
      return { type: ev.type, subject: "fleet", detail: ev.type };
  }
}

/** Where the console goes after a lead handover, from the console_url the old
 * lead answered with: "here" when the new lead serves it at this origin (the
 * tailnet node moves with the lead), "away" to another origin, and "none" when
 * the new lead serves no console. */
export type ConsoleAfterHandover = { where: "here" } | { where: "away"; url: string } | { where: "none" };

export function consoleAfterHandover(consoleURL: string, origin: string): ConsoleAfterHandover {
  let u: URL;
  try {
    u = new URL(consoleURL);
  } catch {
    return { where: "none" };
  }
  return u.origin === origin ? { where: "here" } : { where: "away", url: u.href };
}

function parseSemver(v: string): [number, number, number, string] | null {
  const m = /^v(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$/.exec(v.trim());
  if (!m) return null;
  return [Number(m[1]), Number(m[2]), Number(m[3]), m[4] ?? ""];
}

/** isBehindLead is whether w runs an older hutchd than the lead machine. */
export function isBehindLead(w: Worker, lead?: Worker): boolean {
  if (!lead || w.lead || !w.version || !lead.version) return false;
  const a = parseSemver(w.version);
  const b = parseSemver(lead.version);
  if (!a || !b) return false;
  for (let i = 0; i < 3; i++) {
    if (a[i] !== b[i]) return (a[i] as number) < (b[i] as number);
  }
  if (a[3] === b[3]) return false;
  if (a[3] === "") return false;
  if (b[3] === "") return true;
  return a[3] < b[3];
}

/** msg about a box just made, with what failed or was skipped in setting it up. */
export function withWarnings(msg: string, box: { warnings?: string[] | undefined }): string {
  return box.warnings?.length ? `${msg}. Warning: ${box.warnings.join("; ")}` : msg;
}
