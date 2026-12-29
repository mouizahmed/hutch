import { useEffect, useRef, useState } from "react";
import { AgentIcon, PixelClose as X, PixelPlay as Play, PixelShield as Shield, PixelStop as Square } from "./PixelIcons";
import { useProfileModels } from "../lib/hooks";
import { EffortSelect, ModelPicker, ProviderSelect } from "./ModelFields";
import { keptEffort, modelEfforts } from "../lib/models";
import { PixelSelect } from "./PixelSelect";
import { SidePanel } from "./SidePanel";
import { api, type Autonomy, type Box, type HeadlessEvent, errText } from "../lib/api";

interface PromptDrawerProps {
  box: Box;
  onClose: () => void;
  onBoxUpdated: () => void;
}

export function PromptDrawer({ box, onClose, onBoxUpdated }: PromptDrawerProps) {
  const offers = useProfileModels(box.profile);
  const { agents } = offers;
  const [agentChoice, setAgent] = useState("");
  // Unchosen, hutchd picks; this is the menus' best guess.
  const agent = agentChoice || ((agents.find((a) => a.default) ?? agents[0])?.name ?? "");
  const [model, setModel] = useState("");
  const [provider, setProvider] = useState("");
  const [effortChoice, setEffort] = useState("");
  const efforts = modelEfforts(offers, agent, provider, model);
  const effort = keptEffort(efforts, effortChoice);
  // "" asks for nothing: your setting and the environment's decide.
  const [autonomy, setAutonomy] = useState<Autonomy | "">("");
  const [dir, setDir] = useState("");
  const [prompt, setPrompt] = useState("");
  const [sessionId, setSessionId] = useState("");
  const [events, setEvents] = useState<HeadlessEvent[]>([]);
  const [running, setRunning] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const abortRef = useRef<AbortController | null>(null);
  const streamEndRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    streamEndRef.current?.scrollIntoView({ behavior: "smooth" });
  }, [events]);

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
      { type: "prompt", text: `${agentChoice || "default agent"}: ${text}` },
    ]);

    try {
      await api.runPromptStream(
        box.id,
        {
          prompt: text,
          // A model or provider is one of the menus' agent, so that one is named.
          agent: agentChoice || (model || provider || effort ? agent : undefined),
          model: model || undefined,
          reasoning_effort: effort || undefined,
          provider: provider || undefined,
          autonomy: autonomy || undefined,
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
    <SidePanel label={`Headless run in ${box.id}`} onClose={onClose} className="w-[600px]">
      <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
        <div>
          <div className="text-ui-body font-semibold">
            Headless run · <span className="font-mono">{box.id}</span>
          </div>
          <div className="font-mono text-ui-meta text-ink-3">
            POST /v1/boxes/{box.id}/run {sessionId ? `· session ${sessionId.slice(0, 10)}` : ""}
          </div>
        </div>
        <button
          type="button"
          onClick={onClose}
          className="inline-flex ui-button-secondary items-center gap-1 px-4"
        >
          <X className="h-4 w-4" />
          Close
        </button>
      </div>

      {/* Streamed timeline */}
      <div className="flex-1 space-y-2.5 overflow-auto p-5">
        {asleep && (
          <div className="rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-ui-meta text-ink-2">
            Box <span className="font-mono text-ink">{box.id}</span> is currently <span className="text-sleep">{box.state}</span>. Running a prompt will wake it first.
          </div>
        )}

        {events.length === 0 && (
          <div className="rounded-[2px] border border-line px-4 py-6 text-center text-ui-body text-ink-3">
            One-shot structured agent run. Tool calls, outputs, and token usage stream live below.
          </div>
        )}

        {events.map((ev, idx) => (
          <div key={idx} className="rounded-[2px] border border-line bg-surface p-3">
            <div className="mb-1 flex items-center justify-between font-mono text-ui-caption text-ink-3">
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
              <div className={`whitespace-pre-wrap text-ui-body ${ev.type === "thinking" ? "italic text-ink-3" : "text-ink"}`}>
                {ev.text}
              </div>
            )}
            {ev.input !== undefined && (
              <pre className="mt-1 overflow-x-auto font-mono text-ui-meta text-ink-2">
                {typeof ev.input === "string" ? ev.input : JSON.stringify(ev.input, null, 2)}
              </pre>
            )}
            {ev.output && (
              <pre className="mt-1 max-h-48 overflow-auto font-mono text-ui-meta text-ink-2">{ev.output}</pre>
            )}
            {ev.error && <div className="text-ui-meta text-err">{ev.error}</div>}
            {ev.usage && (
              <div className="mt-1 font-mono text-ui-caption text-ink-3">
                in {ev.usage.input_tokens ?? 0} · out {ev.usage.output_tokens ?? 0}
                {ev.usage.cost_usd !== undefined ? ` · $${ev.usage.cost_usd.toFixed(4)}` : ""}
              </div>
            )}
          </div>
        ))}

        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-meta text-err">
            {error}
          </div>
        )}
        <div ref={streamEndRef} />
      </div>

      {/* Composer */}
      <div className="border-t border-line bg-surface p-4">
        <div className="mb-2.5 grid grid-cols-2 gap-2">
          <PixelSelect
            ariaLabel="Agent"
            value={agentChoice}
            onChange={(v) => {
              setAgent(v);
              setModel("");
              setProvider("");
            }}
            icon={<AgentIcon agent={agent} />}
            options={[{ value: "", label: "default agent" }, ...agents.map(a => ({ value: a.name, label: a.display_name || a.name }))]}
          />
          <PixelSelect
            ariaLabel="Autonomy"
            value={autonomy}
            onChange={setAutonomy}
            icon={<Shield />}
            options={[
              { value: "", label: "autonomy: default" },
              { value: "full", label: "autonomy: full" },
              { value: "ask", label: "autonomy: ask" },
            ]}
          />
          <ProviderSelect
            from={offers}
            agent={agent}
            value={provider}
            onChange={(v) => {
              setProvider(v);
              setModel("");
            }}
          />
          <ModelPicker key={`${agent} ${provider}`} from={offers} agent={agent} provider={provider} value={model} placeholder="model (default)" onChange={setModel} />
          <EffortSelect levels={efforts} value={effort} onChange={setEffort} unset="effort: default" />
        </div>

        <input
          type="text"
          value={dir}
          onChange={(e) => setDir(e.target.value)}
          placeholder="working dir (default: /workspace)"
          className="ui-input mb-2.5 w-full"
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
          className="ui-textarea mb-2.5 w-full resize-none"
        />

        <div className="flex items-center justify-between">
          <span className="font-mono text-ui-caption text-ink-3">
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
                className="ui-button-secondary px-4"
              >
                Reset
              </button>
            )}
            {running ? (
              <button
                type="button"
                onClick={stopRun}
                className="inline-flex ui-button items-center gap-1.5 border border-err-line bg-err-bg px-4 text-err"
              >
                <Square className="h-4 w-4" />
                Stop
              </button>
            ) : (
              <button
                type="button"
                disabled={!prompt.trim()}
                onClick={() => void handleRun(asleep)}
                className="inline-flex ui-button-primary items-center gap-1.5 px-4 disabled:opacity-40"
              >
                <Play className="h-4 w-4" />
                {asleep ? "Wake & run" : "Run"}
              </button>
            )}
          </div>
        </div>
      </div>
    </SidePanel>
  );
}
