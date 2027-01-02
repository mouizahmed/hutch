import { useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Button, Disclosure, DisclosurePanel } from "react-aria-components";
import { AgentIcon, PixelAttachment as Paperclip, PixelChevronRight as ChevronRight, PixelClose as X, PixelPlay as Play, PixelSliders as Sliders, PixelStop as Square } from "./PixelIcons";
import { useProfileModels } from "../lib/hooks";
import { EffortSelect, ModelPicker, ProviderSelect } from "./ModelFields";
import { keptEffort, modelEfforts } from "../lib/models";
import { PixelSelect } from "./PixelSelect";
import { AttachmentChips, useAttachments } from "./Attachments";
import { IconButton } from "./Buttons";
import { SidePanel } from "./SidePanel";
import { SkeletonText, Spinner } from "./Loading";
import { ago } from "../lib/ago";
import { attachmentsBlock, pastesText } from "../lib/attachments";
import { conversationSteps, type RunStep } from "../lib/run";
import { useRuns } from "../lib/runs";
import { api, type Autonomy, type Box, type Run, errText } from "../lib/api";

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
  const { loaded, all, conversation, events, running, error, setError, setOpen, put } = useRuns(box.id, onBoxUpdated);
  const attached = useAttachments(box, onBoxUpdated);
  const blocked = attachmentsBlock(attached.list);
  const fileInput = useRef<HTMLInputElement>(null);
  const [dropping, setDropping] = useState(false);
  const [listing, setListing] = useState(false);
  const [starting, setStarting] = useState(false);
  const last = conversation.at(-1);
  // A session is one agent's: with another picked, a prompt starts its own.
  const replying = !!last?.session_id && last.agent === agent;
  const lastAgent = last?.agent;
  useEffect(() => {
    if (lastAgent) setAgent(lastAgent);
  }, [lastAgent]);
  const [optionsOpen, setOptionsOpen] = useState(false);
  const steps = useMemo(() => conversationSteps(conversation, events), [conversation, events]);
  // New steps scroll into view, unless you scrolled up to read.
  const scroller = useRef<HTMLDivElement>(null);
  const atEnd = useRef(true);
  useEffect(() => {
    const el = scroller.current;
    if (el && atEnd.current) el.scrollTop = el.scrollHeight;
  }, [steps, running, starting, error]);

  const show = (id: string | null) => {
    atEnd.current = true;
    setListing(false);
    setOpen(id);
  };

  const stopRun = async () => {
    if (!running) return;
    try {
      put(await api.stopRun(box.id, running));
    } catch (err) {
      setError(errText(err, "Failed to stop it"));
    }
  };

  const handleRun = async () => {
    const text = prompt.trim();
    if (!text || running || starting || blocked) return;
    setStarting(true);
    setError(null);
    try {
      const run = await api.startRun(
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
          session_id: replying ? last.session_id : undefined,
          attachments: attached.list.length ? attached.list.map((a) => a.path) : undefined,
        },
        box.state !== "running",
      );
      setPrompt("");
      attached.clear();
      put(run);
      show(run.conversation);
    } catch (err) {
      setError(errText(err, "Run failed"));
    } finally {
      setStarting(false);
    }
  };

  const asleep = box.state !== "running";

  const chosen = [provider, model, effort, autonomy, dir.trim()].filter(Boolean).length;

  return (
    <SidePanel label={`Prompt an agent in ${box.id}`} onClose={onClose} className="w-[min(720px,80vw)]">
      <div
        onDragOver={(e) => {
          if (!e.dataTransfer.types.includes("Files")) return;
          e.preventDefault();
          setDropping(true);
        }}
        onDragLeave={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDropping(false);
        }}
        onDrop={(e) => {
          if (!e.dataTransfer.types.includes("Files")) return;
          e.preventDefault();
          setDropping(false);
          attached.add(Array.from(e.dataTransfer.files));
        }}
        className="flex min-h-0 flex-1 flex-col"
      >
      <div className="flex h-11 shrink-0 items-stretch justify-between border-b border-line">
        <div className="flex min-w-0 items-center gap-2 px-3 font-mono text-ui-body">
          <h2 className="font-medium text-ink">Prompt</h2>
          <span className="truncate text-ui-meta text-ink-3">{box.id}</span>
        </div>
        <div className="flex shrink-0 items-center gap-1.5 px-1.5">
          {(conversation.length > 0 || listing) && (
            <button type="button" onClick={() => show(null)} className={headerButton}>
              New
            </button>
          )}
          {all.length > 0 && (
            <button type="button" aria-pressed={listing} onClick={() => setListing((v) => !v)} className={`${headerButton} ${listing ? "bg-surface-2 text-ink" : ""}`}>
              History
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

      {listing ? (
        <History conversations={all} open={conversation[0]?.id} onOpen={show} />
      ) : (
      <div
        ref={scroller}
        onScroll={(e) => {
          const el = e.currentTarget;
          atEnd.current = el.scrollHeight - el.scrollTop - el.clientHeight < 40;
        }}
        className="min-h-0 flex-1 space-y-3 overflow-auto p-3"
      >
        {steps.length === 0 && loaded && !starting && (
          <p className="text-ui-body text-ink-3">
            Give an agent a task and follow each step here. It goes on if you close this. To talk with it in a terminal, start a thread instead.
          </p>
        )}
        {steps.map((step, i) => (
          <Step key={i} step={step} />
        ))}
        {!error && !starting && (!loaded || conversation.some((r) => r.state !== "running" && !events[r.id])) && (
          <SkeletonText lines={4} label="Loading the conversation" className="py-1" />
        )}
        {(running || starting) && (
          <div role="status" className="flex items-center gap-2 text-ui-meta text-ink-3">
            <Spinner className="text-accent" />
            {starting && asleep ? "Waking the box..." : "Working..."}
          </div>
        )}
        {error && <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">{error}</div>}
      </div>
      )}

      <div className={`ui-form shrink-0 border-t border-line p-3 ${dropping ? "bg-accent-bg" : "bg-surface"}`}>
        {optionsOpen && (
          <div id="prompt-options" className="grid grid-cols-2 gap-2">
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
        {attached.list.length > 0 && <AttachmentChips list={attached.list} onRemove={attached.remove} />}
        {(attached.refused || blocked) && (
          <p role="status" className="text-ui-meta text-ink-3">
            {attached.refused || blocked}
          </p>
        )}
        <textarea
          rows={3}
          autoFocus
          aria-label="Prompt"
          value={prompt}
          onChange={(e) => setPrompt(e.target.value)}
          onPaste={(e) => {
            if (pastesText(e.clipboardData.types)) return;
            e.preventDefault();
            attached.add(Array.from(e.clipboardData.files));
          }}
          onKeyDown={(e) => {
            if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
              e.preventDefault();
              void handleRun();
            }
          }}
          placeholder={replying ? "Reply to the agent" : asleep ? "What should the agent do? Running it wakes the box." : "What should the agent do?"}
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
            }}
            icon={<AgentIcon agent={agent} />}
            options={[{ value: "", label: "Default agent" }, ...agents.map((a) => ({ value: a.name, label: a.display_name || a.name }))]}
            className="max-w-[200px]"
          />
          <IconButton icon={<Paperclip />} label="Attach files" onClick={() => fileInput.current?.click()} />
          <input
            ref={fileInput}
            type="file"
            multiple
            hidden
            onChange={(e) => {
              attached.add(Array.from(e.target.files ?? []));
              e.target.value = "";
            }}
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
            <button type="button" onClick={() => void stopRun()} className="ml-auto inline-flex ui-button shrink-0 items-center gap-2 border border-err-line bg-err-bg px-4 text-err">
              <Square className="h-4 w-4" />
              Stop
            </button>
          ) : (
            <button
              type="button"
              title="⌘/Ctrl+Enter"
              disabled={!prompt.trim() || starting || !!blocked}
              onClick={() => void handleRun()}
              className="ml-auto inline-flex ui-button-primary shrink-0 items-center gap-2 border border-cta px-4 disabled:opacity-40"
            >
              <Play className="h-4 w-4" />
              {asleep ? "Wake and run" : "Run"}
            </button>
          )}
        </div>
      </div>
      </div>
    </SidePanel>
  );
}

const headerButton = "h-8 rounded-[2px] px-2.5 text-ui-meta text-ink-2 hover:bg-surface-2 hover:text-ink";

/** The box's earlier conversations, the last used first. */
function History({ conversations, open, onOpen }: { conversations: Run[][]; open: string | undefined; onOpen: (conversation: string) => void }) {
  return (
    <div className="min-h-0 flex-1 divide-y-2 divide-bg overflow-auto">
      {conversations.map((runs) => {
        const [first] = runs;
        const last = runs.at(-1);
        if (!first || !last) return null;
        return (
          <button
            key={first.conversation}
            type="button"
            onClick={() => onOpen(first.conversation)}
            className={`flex w-full items-center gap-3 px-3 py-2.5 text-left ${first.id === open ? "bg-surface-3" : "bg-surface hover:bg-surface-2"}`}
          >
            <AgentIcon agent={first.agent} className="h-5 w-5 shrink-0 text-ink-2" />
            <span className="min-w-0 flex-1">
              <span className="block truncate text-ui-body text-ink">{first.prompt}</span>
              <span className="block font-mono text-ui-meta text-ink-3">
                {ago(Date.parse(last.started) / 1000)}
                {runs.length > 1 && ` · ${runs.length} prompts`}
              </span>
            </span>
            {last.state === "running" && <Spinner className="text-accent" />}
            {last.state === "failed" && <span className="shrink-0 font-mono text-ui-meta text-err">failed</span>}
            {last.state === "stopped" && <span className="shrink-0 font-mono text-ui-meta text-ink-3">stopped</span>}
          </button>
        );
      })}
    </div>
  );
}

function Field({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="ui-label">{label}</div>
      {children}
    </div>
  );
}

function Step({ step }: { step: RunStep }) {
  switch (step.kind) {
    case "prompt":
      return (
        <div className="rounded-[2px] bg-surface-2 px-3 py-2 text-ui-body break-words whitespace-pre-wrap text-ink">
          {step.text}
          {step.files && <div className="mt-1 font-mono text-ui-meta text-ink-3">Attached: {step.files.join(", ")}</div>}
        </div>
      );
    case "text":
      return <div className="text-ui-body break-words whitespace-pre-wrap text-ink">{step.text}</div>;
    case "note":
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
