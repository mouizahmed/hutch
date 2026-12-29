import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Button, Disclosure, DisclosurePanel } from "react-aria-components";
import { AgentIcon, PixelChevronRight as ChevronRight, PixelClose as X, PixelPlay as Play, PixelSliders as Sliders, PixelStop as Square } from "./PixelIcons";
import { useProfileModels } from "../lib/hooks";
import { EffortSelect, ModelPicker, ProviderSelect } from "./ModelFields";
import { keptEffort, modelEfforts } from "../lib/models";
import { PixelSelect } from "./PixelSelect";
import { SidePanel } from "./SidePanel";
import { Spinner } from "./Loading";
import { runSteps, type RunStep } from "../lib/run";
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
  const [optionsOpen, setOptionsOpen] = useState(false);
  const steps = useMemo(() => runSteps(events), [events]);
  // New steps scroll into view, unless you scrolled up to read.
  const scroller = useRef<HTMLDivElement>(null);
  const atEnd = useRef(true);
  useEffect(() => {
    const el = scroller.current;
    if (el && atEnd.current) el.scrollTop = el.scrollHeight;
  }, [steps, running, error]);

  const stopRun = () => {
    abortRef.current?.abort();
    abortRef.current = null;
    setRunning(false);
    setEvents((prev) => [...prev, { type: "stopped", text: "Stopped." }]);
  };

  const handleRun = async (wake = false) => {
    const text = prompt.trim();
    if (!text || running) return;
    setRunning(true);
    setError(null);
    const ctrl = new AbortController();
    abortRef.current = ctrl;

    atEnd.current = true;
    setEvents((prev) => [...prev, { type: "prompt", text }]);
    setPrompt("");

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
      onBoxUpdated();
    } catch (err) {
      if ((err as Error).name !== "AbortError") {
        setEvents((prev) => [...prev, { type: "exit" }]);
        setError(errText(err, "Run failed"));
        // To try again, unless another was typed meanwhile.
        setPrompt((typed) => typed || text);
      }
    } finally {
      abortRef.current = null;
      setRunning(false);
    }
  };

  const asleep = box.state !== "running";

  const chosen = [provider, model, effort, autonomy, dir.trim()].filter(Boolean).length;

  return (
    <SidePanel label={`Prompt an agent in ${box.id}`} onClose={onClose} className="w-[min(720px,80vw)]">
      <div className="flex h-11 shrink-0 items-stretch justify-between border-b border-line">
        <div className="flex min-w-0 items-center gap-2 px-3 font-mono text-ui-body">
          <h2 className="font-medium text-ink">Prompt</h2>
          <span className="truncate text-ui-meta text-ink-3">{box.id}</span>
        </div>
        <div className="flex shrink-0 items-center gap-1.5 px-1.5">
          {events.length > 0 && !running && (
            <button
              type="button"
              onClick={() => {
                setSessionId("");
                setEvents([]);
                setError(null);
              }}
              className="h-8 rounded-[2px] px-2.5 text-ui-meta text-ink-2 hover:bg-surface-2 hover:text-ink"
            >
              Start over
            </button>
          )}
          <button
            type="button"
            onClick={onClose}
            aria-label="Close"
            title="Close"
            className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] text-ink-2 transition hover:bg-err-bg hover:text-err"
          >
            <X className="h-5 w-5" />
          </button>
        </div>
      </div>

      <div
        ref={scroller}
        onScroll={(e) => {
          const el = e.currentTarget;
          atEnd.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
        className="min-h-0 flex-1 space-y-3 overflow-auto p-3"
      >
        {steps.length === 0 && (
          <p className="text-ui-body text-ink-3">
            Give an agent a task and follow each step here. To talk with it in a terminal, start a thread instead.
          </p>
        )}
        {steps.map((step, i) => (
          <Step key={i} step={step} />
        ))}
        {running && (
          <div role="status" className="flex items-center gap-2 text-ui-meta text-ink-3">
            <Spinner className="text-accent" />
            {asleep ? "Waking the box..." : "Working..."}
          </div>
        )}
        {error && <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">{error}</div>}
      </div>

      <div className="shrink-0 space-y-3 border-t border-line bg-surface p-3">
        {optionsOpen && (
          <div id="prompt-options" className="grid grid-cols-2 gap-3">
            <Field label="Provider">
              <ProviderSelect
                from={offers}
                agent={agent}
                value={provider}
                onChange={(v) => {
                  setProvider(v);
                  setModel("");
                }}
              />
            </Field>
            <Field label="Model">
              <ModelPicker key={`${agent} ${provider}`} from={offers} agent={agent} provider={provider} value={model} onChange={setModel} />
            </Field>
            {efforts.length > 0 && (
              <Field label="Reasoning effort">
                <EffortSelect levels={efforts} value={effort} onChange={setEffort} />
              </Field>
            )}
            <Field label="Autonomy">
              <PixelSelect
                ariaLabel="Autonomy"
                value={autonomy}
                onChange={setAutonomy}
                options={[
                  { value: "", label: "Default" },
                  { value: "full", label: "Full" },
                  { value: "ask", label: "Ask" },
                ]}
              />
            </Field>
            <Field label="Folder">
              <input type="text" aria-label="Folder" value={dir} onChange={(e) => setDir(e.target.value)} placeholder="/workspace" className="ui-input w-full" />
            </Field>
          </div>
        )}
        <textarea
          rows={3}
          autoFocus
          aria-label="Prompt"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
              e.preventDefault();
              void handleRun(asleep);
            }
          }}
          placeholder={sessionId ? "Reply to the agent" : asleep ? "What should the agent do? Running it wakes the box." : "What should the agent do?"}
          className="ui-textarea block w-full resize-none"
        />
        <div className="flex items-center gap-2">
          <PixelSelect
            ariaLabel="Agent"
            value={agentChoice}
            onChange={(v) => {
              setAgent(v);
              setModel("");
              setProvider("");
              // A session is one agent's: another starts its own.
              setSessionId("");
            }}
            icon={<AgentIcon agent={agent} />}
            options={[{ value: "", label: "Default agent" }, ...agents.map((a) => ({ value: a.name, label: a.display_name || a.name }))]}
            className="max-w-[200px]"
          />
          <button
            type="button"
            aria-expanded={optionsOpen}
            aria-controls="prompt-options"
            onClick={() => setOptionsOpen((v) => !v)}
            className={`inline-flex h-11 shrink-0 items-center gap-2 rounded-[2px] border px-3 text-ui-body text-ink-2 hover:border-line-2 hover:bg-bg hover:text-ink ${optionsOpen ? "border-line-2 bg-bg" : "border-transparent"}`}
          >
            <Sliders className="h-5 w-5" />
            <span className="max-sm:sr-only">Options</span>
            {chosen > 0 && <span className="font-mono text-ui-meta text-accent-ink">{chosen}</span>}
          </button>
          {running ? (
            <button type="button" onClick={stopRun} className="ml-auto inline-flex ui-button shrink-0 items-center gap-2 border border-err-line bg-err-bg px-4 text-err">
              <Square className="h-4 w-4" />
              Stop
            </button>
          ) : (
            <button
              type="button"
              title="⌘/Ctrl+Enter"
              disabled={!prompt.trim()}
              onClick={() => void handleRun(asleep)}
              className="ml-auto inline-flex ui-button-primary shrink-0 items-center gap-2 border border-cta px-4 disabled:opacity-40"
            >
              <Play className="h-4 w-4" />
              {asleep ? "Wake and run" : "Run"}
            </button>
          )}
        </div>
      </div>
    </SidePanel>
  );
}

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="mb-1 text-ui-meta text-ink-3">{label}</div>
      {children}
    </div>
  );
}

function Step({ step }: { step: RunStep }) {
  switch (step.kind) {
    case "prompt":
      return <div className="rounded-[2px] bg-surface-2 px-3 py-2 text-ui-body break-words whitespace-pre-wrap text-ink">{step.text}</div>;
    case "text":
      return <div className="text-ui-body break-words whitespace-pre-wrap text-ink">{step.text}</div>;
    case "stopped":
      return <div className="text-ui-meta text-ink-3">{step.text}</div>;
    case "thinking":
      return <div className="text-ui-meta break-words whitespace-pre-wrap text-ink-3 italic">{step.text}</div>;
    case "error":
      return <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta break-words whitespace-pre-wrap text-err">{step.text}</div>;
    case "end":
      return (
        <div className="font-mono text-ui-caption text-ink-3">
          {step.tokensIn.toLocaleString()} tokens in, {step.tokensOut.toLocaleString()} out
          {step.cost > 0 && `, $${step.cost.toFixed(4)}`}
        </div>
      );
    case "tool":
      return (
        <Disclosure className="rounded-[2px] bg-surface font-mono text-ui-meta">
          <Button
            slot="trigger"
            className="group inset-focus flex min-h-9 w-full cursor-pointer items-center gap-2 px-3 text-left text-ink-2 outline-none hover:bg-surface-2 hover:text-ink"
          >
            <ChevronRight className="h-4 w-4 shrink-0 text-ink-3 transition-transform group-aria-expanded:rotate-90" />
            <span className="min-w-0 flex-1 truncate">{step.label}</span>
            {step.state === "failed" && <span className="shrink-0 text-err">failed</span>}
            {step.state === "stopped" && <span className="shrink-0 text-ink-3">stopped</span>}
            {step.state === "running" && <Spinner className="text-accent" />}
          </Button>
          <DisclosurePanel>
            <pre className="max-h-64 overflow-auto border-t-2 border-bg px-3 py-2 break-words whitespace-pre-wrap text-ink-2">
              {step.input && <span className="mb-2 block text-ink">{step.input}</span>}
              {step.output?.trim() || (step.state === "running" ? "Running..." : "No output.")}
            </pre>
          </DisclosurePanel>
        </Disclosure>
      );
  }
}
