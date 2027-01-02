import type { HeadlessEvent, Run } from "./api";
import { fileName } from "./attachments.ts";

/** One thing to show of a box's agent runs. */
export type RunStep =
  | { kind: "prompt"; text: string; files?: string[] }
  | { kind: "text" | "thinking" | "error" | "note"; text: string }
  | { kind: "tool"; id?: string | undefined; label: string; input?: string | undefined; output?: string | undefined; state: "running" | "done" | "failed" | "stopped" }
  | { kind: "end"; tokensIn: number; tokensOut: number; cost: number };

/** Where a box's detached commands are remembered, so a reopened drawer can read them. */
export const savedCommandsKey = (box: string) => `hutch.commands.${box}`;

/** Signing out leaves none of the command lines typed here in the browser. */
export function forgetCommands() {
  try {
    for (const k of Object.keys(localStorage)) if (k.startsWith(savedCommandsKey(""))) localStorage.removeItem(k);
  } catch {
    // storage unavailable: nothing was saved
  }
}

/** The command an agent's own shell wrapper runs, when its quoting is plain. */
const unwrap = (command: string) => {
  const m = /^\/bin\/(?:ba|z)?sh -lc (?:'([^']*)'|"([^"\\$`]*)"|([^\s'"\\]+))$/.exec(command);
  return m?.[1] ?? m?.[2] ?? m?.[3] ?? command;
};

/** What a tool call does in one line, like "ls -la" or "Read src/app.ts". */
export function toolLabel(name: string, input: unknown): string {
  const args = input && typeof input === "object" ? (input as Record<string, unknown>) : {};
  if (typeof args.command === "string" && args.command) return unwrap(args.command);
  const about = ["file_path", "filePath", "path", "pattern", "query", "url", "description"].map((k) => args[k]).find((v) => typeof v === "string" && v);
  const title = name.replace(/_/g, " ");
  return typeof about === "string" ? `${title} ${about}` : title;
}

const inputText = (input: unknown) => {
  if (input === undefined || input === null) return undefined;
  if (typeof input === "string") return input;
  const { command } = input as { command?: unknown };
  return typeof command === "string" ? unwrap(command) : JSON.stringify(input, null, 2);
};

/** The steps of the runs in events, each begun by its prompt. What an agent reports about itself is left out. */
export function runSteps(events: HeadlessEvent[]): RunStep[] {
  const steps: RunStep[] = [];
  // Where this run began: tool IDs start over in the next.
  let from = 0;
  let stderr = "";
  const said = (kind: RunStep["kind"]) => steps.slice(from).some((s) => s.kind === kind);
  const tool = (ev: HeadlessEvent) => {
    const at = ev.tool_id ? steps.findIndex((s, i) => i >= from && s.kind === "tool" && s.id === ev.tool_id) : -1;
    const old = steps[at];
    return { at: at < 0 ? steps.length : at, old: old?.kind === "tool" ? old : undefined };
  };
  // Nothing more comes for the calls still open once the run is over.
  const over = () => steps.forEach((s, i) => s.kind === "tool" && s.state === "running" && (steps[i] = { ...s, state: "stopped" }));
  for (const ev of events) {
    const text = (ev.text ?? "").trim();
    switch (ev.type) {
      case "prompt":
        from = steps.length;
        stderr = "";
        steps.push({ kind: "prompt", text, ...(ev.attachments && { files: ev.attachments.map(fileName) }) });
        break;
      case "text":
      case "thinking":
        if (text) steps.push({ kind: ev.type, text });
        break;
      case "tool_use": {
        const { at, old } = tool(ev);
        steps[at] = { kind: "tool", id: ev.tool_id, label: toolLabel(ev.tool_name || "tool", ev.tool_input), input: inputText(ev.tool_input), output: old?.output, state: old?.state ?? "running" };
        break;
      }
      case "tool_result": {
        const { at, old } = tool(ev);
        steps[at] = { ...(old ?? { kind: "tool", id: ev.tool_id, label: toolLabel(ev.tool_name || "tool", undefined) }), output: ev.tool_output, state: ev.is_error ? "failed" : "done" };
        break;
      }
      case "result": {
        // Some agents repeat their last message here, others say it only here.
        if (text && !said("text")) steps.push({ kind: ev.is_error ? "error" : "text", text });
        const { input_tokens = 0, output_tokens = 0, cost_usd = 0 } = ev.usage ?? {};
        if (!input_tokens && !output_tokens && !cost_usd) break;
        const at = steps.findIndex((s, i) => i >= from && s.kind === "end");
        const old = steps[at];
        const before = old?.kind === "end" ? old : { tokensIn: 0, tokensOut: 0, cost: 0 };
        if (at >= 0) steps.splice(at, 1);
        steps.push({ kind: "end", tokensIn: before.tokensIn + input_tokens, tokensOut: before.tokensOut + output_tokens, cost: before.cost + cost_usd });
        break;
      }
      case "stderr":
        stderr += ev.text ?? "";
        break;
      case "error":
        steps.push({ kind: "error", text: text || ev.error || "The run failed" });
        break;
      case "stopped":
        over();
        steps.push({ kind: "note", text });
        break;
      case "note":
        steps.push({ kind: "note", text });
        break;
      case "exit":
        over();
        if (ev.exit_code && !said("error")) steps.push({ kind: "error", text: stderr.trim() || `The agent ended with exit code ${ev.exit_code}` });
        break;
    }
  }
  return steps;
}

/** A box's runs as the conversations they make up, the last used first; each has its runs from the first. */
export function conversations(runs: Run[]): Run[][] {
  const by = new Map<string, Run[]>();
  // runs has the newest first.
  for (const r of runs) by.set(r.conversation, [r, ...(by.get(r.conversation) ?? [])]);
  return [...by.values()];
}

/** What a conversation shows: each run's prompt, its events as far as they're read, and how it ended. */
export function conversationSteps(runs: Run[], events: Partial<Record<string, HeadlessEvent[]>>): RunStep[] {
  return runSteps(
    runs.flatMap((r) => {
      const all: HeadlessEvent[] = [{ type: "prompt", text: r.prompt, attachments: r.attachments }, ...(events[r.id] ?? [])];
      // One cut off never said it ended.
      if (r.state !== "running") all.push({ type: "exit" });
      if (r.state === "stopped") all.push({ type: "stopped", text: r.error ? `Stopped: ${r.error}.` : "Stopped." });
      // The agent's own error says more.
      else if (r.state === "failed" && r.error && !all.some((ev) => ev.type === "error")) all.push({ type: "error", text: r.error });
      if (r.truncated) all.push({ type: "note", text: "Some of this run was too long to keep." });
      return all;
    }),
  );
}
