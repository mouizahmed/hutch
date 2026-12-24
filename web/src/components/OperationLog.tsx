import { useEffect, useRef } from "react";
import type { Box, DoctorCheck } from "../lib/api";
import { Spinner } from "./Loading";
import {
  PixelCheck as Check,
  PixelClose as X,
  PixelTerminal as Terminal,
  PixelWarning as AlertTriangle,
} from "./PixelIcons";

export interface ActiveOperation {
  title: string;
  subtitle?: string | undefined;
  running: boolean;
  logs: Array<{ stream: "stdout" | "stderr"; text: string }>;
  error?: string | null | undefined;
  doneMessage?: string | null | undefined;
  checks?: DoctorCheck[] | undefined;
  resultBox?: Box | undefined;
  /** hutchd's ID for it, once it has started; Cancel needs it. */
  opId?: string | undefined;
  /** The stream dropped and the console is following the operation again. */
  reconnecting?: boolean | undefined;
  /** Where the box is after hutchd restarted mid-operation. */
  boxNote?: string | null | undefined;
  /** Cancels the operation on hutchd. */
  onCancel?: (() => void) | undefined;
  /** Stops following it; the operation goes on. */
  onDetach?: (() => void) | undefined;
  /** Runs the same request again. */
  onRetry?: (() => void) | undefined;
}

// Installers colour their output for a terminal; this log shows plain text.
const ANSI = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])/g;

/** Joins neighbouring chunks of a stream, so a sequence split between two is whole, then strips. */
function plainLogs(logs: ActiveOperation["logs"]): ActiveOperation["logs"] {
  const joined: ActiveOperation["logs"] = [];
  for (const chunk of logs) {
    const last = joined.at(-1);
    if (last?.stream === chunk.stream) last.text += chunk.text;
    else joined.push({ ...chunk });
  }
  return joined.map((c) => ({ ...c, text: c.text.replace(ANSI, "") }));
}

export function OperationLogDrawer({
  op,
  onClose,
  onOpenBoxConsole,
}: {
  op: ActiveOperation;
  onClose: () => void;
  onOpenBoxConsole?: ((box: Box) => void) | undefined;
}) {
  const endRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    endRef.current?.scrollIntoView({ behavior: "auto" });
  }, [op.logs.length, op.error, op.doneMessage]);

  return (
    <div className="fixed inset-0 z-50 flex justify-end bg-black/75">
      <div className="flex h-full w-full max-w-[760px] flex-col border-l border-line bg-bg">
        <div className="ui-card-header">
          <div className="min-w-0 flex-1">
            <div className="flex items-center gap-2.5">
              {op.running ? (
                <Spinner className="text-accent" />
              ) : (
                <span
                  className={`h-2 w-2 rounded-full ${op.error ? "bg-err" : "bg-ok-dot"}`}
                />
              )}
              <h2 className="truncate text-ui-section font-medium text-ink">{op.title}</h2>
            </div>
            {op.subtitle && (
              <div className="mt-0.5 truncate font-mono text-ui-meta text-ink-3">{op.subtitle}</div>
            )}
          </div>
          <div className="flex items-center gap-2">
            {op.running && op.onCancel && (
              <button
                type="button"
                onClick={op.onCancel}
                className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90"
              >
                Cancel
              </button>
            )}
            <button
              type="button"
              onClick={onClose}
              className="inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink"
              title={op.running ? "Close. The operation continues on the machine." : "Close"}
            >
              <X className="h-6 w-6" />
            </button>
          </div>
        </div>

        <div className="flex-1 overflow-y-auto p-5">
          <div className="min-h-[260px] rounded-[2px] bg-surface p-4 font-mono text-ui-meta leading-relaxed text-ink">
            {op.logs.length === 0 ? (
              <div className="flex items-center gap-2.5 text-ink-3">
                {op.running ? (
                  <>
                    <Spinner />
                    <span>Starting operation...</span>
                  </>
                ) : (
                  "No log output."
                )}
              </div>
            ) : (
              <pre className="whitespace-pre-wrap break-words">
                {plainLogs(op.logs).map((chunk, i) => (
                  <span key={i} className={chunk.stream === "stderr" ? "text-warn" : "text-ink"}>
                    {chunk.text}
                  </span>
                ))}
              </pre>
            )}
            <div ref={endRef} />
          </div>

          {op.running && (
            <div className="mt-3 text-ui-meta text-ink-3">
              {op.reconnecting && <div className="text-warn">Connection to hutchd lost; reconnecting…</div>}
              <div>Closing this only stops following. The operation continues on the machine.</div>
            </div>
          )}

          {op.checks && op.checks.length > 0 && (
            <div className="mt-4 rounded-[2px] bg-surface">
              <div className="border-b border-line px-4 py-2.5 text-ui-meta font-medium text-ink-3">
                Doctor Checks ({op.checks.length})
              </div>
              <div className="divide-y-2 divide-bg">
                {op.checks.map((c, idx) => (
                  <div key={idx} className="px-4 py-3 text-ui-body">
                    <div className="flex items-center gap-2">
                      <span
                        className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-ui-caption uppercase ${
                          c.status === "ok"
                            ? "border-ok-line bg-ok-bg text-ok"
                            : c.status === "warn"
                              ? "border-warn text-warn"
                              : "border-err-line bg-err-bg text-err"
                        }`}
                      >
                        {c.status}
                      </span>
                      <span className="font-mono font-medium text-ink">{c.name}</span>
                    </div>
                    {c.detail && <div className="mt-1 text-ink-2">{c.detail}</div>}
                    {c.fix && (
                      <div className="mt-1 font-mono text-ui-meta text-ink-3">Fix: {c.fix}</div>
                    )}
                  </div>
                ))}
              </div>
            </div>
          )}

          {op.error && (
            <div className="mt-4 flex items-start gap-2.5 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-ui-body text-err">
              <AlertTriangle className="mt-0.5 h-5 w-5 shrink-0" />
              <div className="min-w-0 flex-1">
                <div className="whitespace-pre-wrap break-words">{op.error}</div>
                {op.boxNote && <div className="mt-1 whitespace-pre-wrap break-words text-ink-2">{op.boxNote}</div>}
              </div>
              {op.onRetry && (
                <button
                  type="button"
                  onClick={op.onRetry}
                  className="inline-flex h-11 shrink-0 items-center rounded-[2px] border border-line-strong bg-bg px-4 text-ui-body text-ink hover:bg-surface-2"
                >
                  Retry
                </button>
              )}
            </div>
          )}

          {!op.running && !op.error && op.doneMessage && (
            <div className="mt-4 flex items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-ui-body text-ok">
              <div className="flex items-center gap-2">
                <Check className="h-5 w-5 shrink-0" />
                <span>{op.doneMessage}</span>
              </div>
              {op.resultBox && onOpenBoxConsole && (
                <button
                  type="button"
                  onClick={() => {
                    if (op.resultBox) onOpenBoxConsole(op.resultBox);
                  }}
                  className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-strong bg-bg px-4 text-ui-body text-ink hover:bg-surface-2"
                >
                  <Terminal className="h-4 w-4" />
                  Open Console
                </button>
              )}
            </div>
          )}
        </div>
      </div>
    </div>
  );
}
