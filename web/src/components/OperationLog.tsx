import { memo, useEffect, useMemo, useRef, useState } from "react";
import type { Box, DoctorCheck } from "../lib/api";
import { elapsed, logSpans, logSteps, type LogChunk, type LogStep } from "../lib/oplog";
import { XTERM_THEME_DARK, XTERM_THEME_LIGHT } from "./ConsoleDrawer";
import { Spinner } from "./Loading";
import { PixelClose as X, PixelTerminal as Terminal } from "./PixelIcons";
import { SidePanel, TERMINAL_WIDTH } from "./SidePanel";

export interface ActiveOperation {
  title: string;
  subtitle?: string | undefined;
  running: boolean;
  logs: LogChunk[];
  error?: string | null | undefined;
  doneMessage?: string | null | undefined;
  checks?: DoctorCheck[] | undefined;
  /** It finished, but part of it failed or was left out. */
  partial?: boolean | undefined;
  /** A box to open a shell in: what it made, or the one a failure left running. */
  resultBox?: Box | undefined;
  /** hutchd's ID for it, once it has started; Cancel needs it. */
  opId?: string | undefined;
  /** The stream dropped and the console is following the operation again. */
  reconnecting?: boolean | undefined;
  /** Where the box is after hutchd restarted mid-operation. */
  boxNote?: string | null | undefined;
  /** It was running already; its log so far is on its way. */
  reopened?: boolean | undefined;
  /** Cancels the operation on hutchd. */
  onCancel?: (() => void) | undefined;
  /** It was asked to stop, which can take a while. */
  canceling?: boolean | undefined;
  /** Stops following it; the operation goes on. */
  onDetach?: (() => void) | undefined;
  /** Runs the same request again. */
  onRetry?: (() => void) | undefined;
}

/** The step under way: a marker sweeping in its brackets, and the time so far when its start was seen. */
function Running({ title, at }: { title: string; at?: number | undefined }) {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const still = window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    const timer = setInterval(() => setNow(Date.now()), still ? 1000 : 125);
    return () => clearInterval(timer);
  }, []);
  const k = Math.floor(now / 125) % 6;
  return (
    <>
      <span aria-hidden className="text-warn">{`[${`${" ".repeat(k < 4 ? k : 6 - k)}***`.padEnd(6)}]`}</span>{" "}
      <span className="text-ink">{title}</span>
      {at !== undefined && <span className="text-ink-3"> ({elapsed(now - at)})</span>}
    </>
  );
}

const Output = memo(function Output({ text, theme }: { text: string; theme: "light" | "dark" }) {
  const colors = theme === "light" ? XTERM_THEME_LIGHT : XTERM_THEME_DARK;
  return logSpans(text).map((s, i) => (
    <span key={i} className={s.bold ? "font-medium" : undefined} style={s.color && { color: colors[s.color] }}>
      {s.text}
    </span>
  ));
});

/** One step as a boot log shows it: [  OK  ], [ FAIL ] or the marker while it runs. */
function Step({ step, state, took, theme }: { step: LogStep; state: "ok" | "failed" | "running"; took?: number | undefined; theme: "light" | "dark" }) {
  return (
    <div>
      {step.title && (
        <div>
          {state === "running" ? (
            <Running title={step.title} at={step.at} />
          ) : (
            <>
              <span className={state === "ok" ? "text-ok" : "text-err"}>{state === "ok" ? "[  OK  ]" : "[ FAIL ]"}</span>{" "}
              <span className="text-ink">{step.title}</span>
              {took !== undefined && took >= 1000 && <span className="text-ink-3"> ({elapsed(took)})</span>}
            </>
          )}
        </div>
      )}
      {step.body && (
        <div className={`text-ink-2 ${step.title ? "pl-[9ch]" : ""}`}>
          <Output text={step.body} theme={theme} />
        </div>
      )}
    </div>
  );
}

const CHECK = {
  ok: ["[  OK  ]", "text-ok"],
  warn: ["[ WARN ]", "text-warn"],
  fail: ["[ FAIL ]", "text-err"],
} as const;

/** An operation's log, in the panel a terminal opens in: opening a box's terminal takes its place. */
export function OperationLogDrawer({
  op,
  theme,
  onClose,
  onOpenBoxConsole,
}: {
  op: ActiveOperation;
  theme: "light" | "dark";
  onClose: () => void;
  onOpenBoxConsole: (box: Box) => void;
}) {
  const scroller = useRef<HTMLDivElement | null>(null);
  // Follows the newest output until you scroll up to read.
  const atEnd = useRef(true);
  useEffect(() => {
    const el = scroller.current;
    if (el && atEnd.current) el.scrollTop = el.scrollHeight;
  }, [op.logs, op.error, op.checks]);
  const steps = useMemo(() => logSteps(op.logs), [op.logs]);
  const { resultBox } = op;
  const bad = !!op.error || !!op.checks?.some((c) => c.status === "fail");

  return (
    <SidePanel label={op.title} onClose={onClose} className={TERMINAL_WIDTH}>
      <div className="flex h-11 shrink-0 items-stretch border-b border-line">
        <div className="flex min-w-0 flex-1 items-center gap-2 px-3.5 font-mono text-ui-body">
          {op.running ? <Spinner className="text-accent" /> : <span className={`h-2 w-2 shrink-0 rounded-full ${bad ? "bg-err" : op.partial ? "bg-warn" : "bg-ok-dot"}`} />}
          <h2 className="truncate font-medium text-ink">{op.title}</h2>
          {op.subtitle && <span className="truncate text-ui-meta text-ink-3">{op.subtitle}</span>}
        </div>
        <div className="flex shrink-0 items-center gap-1.5 px-1.5">
          {op.running && op.onCancel && (
            <button type="button" onClick={op.onCancel} className="h-8 rounded-[2px] border border-err-line bg-err-bg px-3 text-ui-meta text-err hover:opacity-90">
              Cancel
            </button>
          )}
          <button
            type="button"
            onClick={onClose}
            aria-label="Close"
            title={op.running ? "Close. It keeps running on the machine." : "Close"}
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
        className="min-h-0 flex-1 space-y-1.5 overflow-y-auto px-3.5 py-3 font-mono text-ui-body leading-relaxed break-words whitespace-pre-wrap"
      >
        {steps.map((step, i) => {
          const next = steps[i + 1];
          return (
            <Step
              key={i}
              step={step}
              theme={theme}
              state={next ? "ok" : op.running ? "running" : op.error ? "failed" : "ok"}
              took={step.at !== undefined && next?.at !== undefined ? next.at - step.at : undefined}
            />
          );
        })}
        {op.running && steps.length === 0 && <Running title={op.reopened ? "loading the log" : "starting"} />}
        {op.checks?.map((c, i) => {
          const [mark, color] = CHECK[c.status];
          return (
            <div key={i}>
              <span className={color}>{mark}</span> <span className="text-ink">{c.name}</span>
              {c.detail && <div className="pl-[9ch] text-ink-2">{c.detail}</div>}
              {c.fix && <div className="pl-[9ch] text-ink-3">Fix: {c.fix}</div>}
            </div>
          );
        })}
      </div>

      <div className="flex min-h-11 shrink-0 items-center justify-between gap-3 border-t border-line px-3.5 py-1.5 text-ui-meta">
        {op.running ? (
          <span className={op.reconnecting ? "text-warn" : "text-ink-3"}>
            {op.reconnecting ? "Connection to hutchd lost; reconnecting…" : op.canceling ? "Cancelling…" : "It keeps running on the machine if you close this."}
          </span>
        ) : (
          <div role="status" className={`max-h-[30vh] min-w-0 flex-1 overflow-y-auto break-words whitespace-pre-wrap ${bad ? "text-err" : op.partial ? "text-warn" : "text-ok"}`}>
            {op.error || op.doneMessage}
            {op.boxNote && <div className="text-ink-2">{op.boxNote}</div>}
          </div>
        )}
        {!op.running && (resultBox || op.onRetry) && (
          <div className="flex shrink-0 items-center gap-2">
            {resultBox && (
              <button type="button" onClick={() => onOpenBoxConsole(resultBox)} className="inline-flex ui-button-secondary h-8 items-center gap-1.5 px-3">
                <Terminal className="h-4 w-4" />
                Open shell
              </button>
            )}
            {op.onRetry && (
              <button type="button" onClick={op.onRetry} className="ui-button-secondary h-8 px-3">
                Retry
              </button>
            )}
          </div>
        )}
      </div>
    </SidePanel>
  );
}
