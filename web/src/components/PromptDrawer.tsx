import { useEffect, useRef, useState } from "react";
import { AgentIcon, PixelClose as X, PixelPlay as Play, PixelShield as Shield, PixelStop as Square } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { api, type Autonomy, type Box, type HeadlessEvent, type AgentInfo, errText } from "../lib/api";

interface PromptDrawerProps {
  box: Box;
  onClose: () => void;
  onBoxUpdated: () => void;
}

export function PromptDrawer({ box, onClose, onBoxUpdated }: PromptDrawerProps) {
  const [agent, setAgent] = useState("");
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [model, setModel] = useState("");
  const [autonomy, setAutonomy] = useState<Autonomy>("full");
  const [dir, setDir] = useState("");
  const [prompt, setPrompt] = useState("");
  const [sessionId, setSessionId] = useState("");
  const [events, setEvents] = useState<HeadlessEvent[]>([]);
  const [running, setRunning] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const streamEndRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    let live = true;
    api.listAgents(box.profile).then(list => {
      if (!live) return;
      setAgents(list);
      setAgent((list.find(a => a.default) ?? list[0])?.name ?? "");
    }).catch((err: unknown) => live && setError(errText(err, "Failed to load agents")));
    return () => { live = false; };
  }, [box.profile]);

  useEffect(() => {
    streamEndRef.current?.scrollIntoView({ behavior: "smooth" });
  }, [events]);

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [onClose]);

  const stopRun = () => {
    abortRef.current?.abort();
    abortRef.current = null;
    setRunning(false);
  };

  const handleRun = async (wake = false) => {
    const text = prompt.trim();
    if (!text || running) return;
    setRunning(true);
    setError(null);
    const ctrl = new AbortController();
    abortRef.current = ctrl;

    setEvents((prev) => [
      ...prev,
      { type: "prompt", text: `${agent}: ${text}` },
    ]);

    try {
      await api.runPromptStream(
        box.id,
        {
          prompt: text,
          agent,
          model: model.trim() || undefined,
          autonomy,
          dir: dir.trim() || undefined,
          session_id: sessionId || undefined,
        },
        {
          wake: wake || box.state !== "running",
          signal: ctrl.signal,
          onEvent: (ev) => {
            if (ev.session_id) setSessionId(ev.session_id);
            setEvents((prev) => [...prev, ev]);
          },
        },
      );
      setPrompt("");
      onBoxUpdated();
    } catch (err) {
      if ((err as Error).name !== "AbortError") {
        setError(errText(err, "Run failed"));
      }
    } finally {
      abortRef.current = null;
      setRunning(false);
    }
  };

  const asleep = box.state !== "running";

  return (
    <div
      className="fixed inset-0 z-50 flex justify-end bg-[var(--scrim)]"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div className="flex h-full w-full max-w-[600px] flex-col border-l border-line bg-bg text-ink">
        <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
          <div>
            <div className="text-[13px] font-semibold">
              Headless run · <span className="font-mono">{box.id}</span>
            </div>
            <div className="font-mono text-[11.5px] text-ink-3">
              POST /v1/boxes/{box.id}/run {sessionId ? `· session ${sessionId.slice(0, 10)}` : ""}
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="inline-flex h-11 items-center gap-1 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            <X className="h-5 w-5" />
            Close
          </button>
        </div>

        {/* Streamed timeline */}
        <div className="flex-1 space-y-2.5 overflow-auto p-5">
          {asleep && (
            <div className="rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12px] text-ink-2">
              Box <span className="font-mono text-ink">{box.id}</span> is currently <span className="text-sleep">{box.state}</span>. Running a prompt will wake it first.
            </div>
          )}

          {events.length === 0 && (
            <div className="rounded-[2px] border border-line px-4 py-6 text-center text-[12.5px] text-ink-3">
              One-shot structured agent run. Tool calls, outputs, and token usage stream live below.
            </div>
          )}

          {events.map((ev, idx) => (
            <div key={idx} className="rounded-[2px] border border-line bg-surface p-3">
              <div className="mb-1 flex items-center justify-between font-mono text-[11px] text-ink-3">
                <span>
                  {ev.type}
                  {ev.tool ? ` · ${ev.tool}` : ""}
                </span>
                {ev.is_error && <span className="text-err">error</span>}
                {ev.exit_code !== undefined && (
                  <span className={ev.exit_code === 0 ? "text-ok" : "text-err"}>exit {ev.exit_code}</span>
                )}
              </div>
              {ev.text && (
                <div className={`whitespace-pre-wrap text-[12.5px] ${ev.type === "thinking" ? "italic text-ink-3" : "text-ink"}`}>
                  {ev.text}
                </div>
              )}
              {ev.input !== undefined && (
                <pre className="mt-1 overflow-x-auto font-mono text-[11.5px] text-ink-2">
                  {typeof ev.input === "string" ? ev.input : JSON.stringify(ev.input, null, 2)}
                </pre>
              )}
              {ev.output && (
                <pre className="mt-1 max-h-48 overflow-auto font-mono text-[11.5px] text-ink-2">{ev.output}</pre>
              )}
              {ev.error && <div className="text-[12px] text-err">{ev.error}</div>}
              {ev.usage && (
                <div className="mt-1 font-mono text-[11px] text-ink-3">
                  in {ev.usage.input_tokens ?? 0} · out {ev.usage.output_tokens ?? 0}
                  {ev.usage.cost_usd !== undefined ? ` · $${ev.usage.cost_usd.toFixed(4)}` : ""}
                </div>
              )}
            </div>
          ))}

          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12px] text-err">
              {error}
            </div>
          )}
          <div ref={streamEndRef} />
        </div>

        {/* Composer */}
        <div className="border-t border-line bg-surface p-4">
          <div className="mb-2.5 grid grid-cols-3 gap-2">
            <PixelSelect
              ariaLabel="Agent"
              value={agent}
              onChange={setAgent}
              icon={<AgentIcon agent={agent} />}
              options={agents.map(a => ({ value: a.name, label: a.display_name || a.name }))}
            />
            <PixelSelect
              ariaLabel="Autonomy"
              value={autonomy}
              onChange={setAutonomy}
              icon={<Shield />}
              options={[
                { value: "full", label: "autonomy: full" },
                { value: "ask", label: "autonomy: ask" },
              ]}
            />
            <input
              type="text"
              value={model}
              onChange={(e) => setModel(e.target.value)}
              placeholder="model (default)"
              className="h-11 rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
            />
          </div>

          <input
            type="text"
            value={dir}
            onChange={(e) => setDir(e.target.value)}
            placeholder="working dir (default: /workspace)"
            className="mb-2.5 h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3"
          />

          <textarea
            rows={3}
            value={prompt}
            onChange={(e) => setPrompt(e.target.value)}
            onKeyDown={(e) => {
              if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
                e.preventDefault();
                void handleRun(asleep);
              }
            }}
            placeholder="Describe a task to run headlessly inside this box (Ctrl/Cmd+Enter to run)..."
            className="mb-2.5 w-full resize-none rounded-[2px] border border-line-2 bg-bg p-2.5 text-[12.5px] text-ink placeholder-ink-3"
          />

          <div className="flex items-center justify-between">
            <span className="font-mono text-[11px] text-ink-3">
              {sessionId ? "Continues active session" : "Fresh session"}
            </span>
            <div className="flex items-center gap-2">
              {sessionId && !running && (
                <button
                  type="button"
                  onClick={() => {
                    setSessionId("");
                    setEvents([]);
                  }}
                  className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
                >
                  Reset
                </button>
              )}
              {running ? (
                <button
                  type="button"
                  onClick={stopRun}
                  className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-err-line bg-err-bg px-4 text-[13px] font-medium text-err"
                >
                  <Square className="h-5 w-5" />
                  Stop
                </button>
              ) : (
                <button
                  type="button"
                  disabled={!prompt.trim()}
                  onClick={() => void handleRun(asleep)}
                  className="inline-flex h-11 items-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-40"
                >
                  <Play className="h-5 w-5" />
                  {asleep ? "Wake & run" : "Run"}
                </button>
              )}
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
