import { useEffect, useRef, useState } from "react";
import {
  PixelClose as X,
  PixelRefresh as RefreshCw,
  PixelSend as Send,
} from "./PixelIcons";
import { TerminalPane, type PaneState } from "./ConsoleDrawer";
import { api, type Box } from "../lib/api";
import { loadTheme } from "../lib/theme";

const secondaryBtn =
  "inline-flex h-10 items-center justify-center gap-1.5 rounded-[2px] border border-line-2 px-3.5 text-[13.5px] text-ink-2 hover:border-line-strong hover:text-ink disabled:opacity-45";
const primaryBtn =
  "inline-flex h-10 items-center justify-center gap-1.5 rounded-[2px] bg-cta px-3.5 text-[13.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45";

function errText(err: unknown, fallback: string) {
  return err instanceof Error ? err.message : fallback;
}

/**
 * Logs an agent in inside a scratch login box, for agents hutchd can't log in
 * by itself: hutchd starts a box with the agent installed, the agent's login
 * runs in the terminal here, and the login it leaves is saved on hutchd. The
 * box is removed when this closes.
 */
export function LoginBoxSheet({
  adapter,
  onClose,
  onDone,
}: {
  adapter: string;
  onClose: () => void;
  onDone: (name: string) => void;
}) {
  const [log, setLog] = useState("");
  const [box, setBox] = useState<Box | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [term, setTerm] = useState<PaneState>({
    status: "connecting",
    msg: "",
    cols: 0,
    rows: 0,
  });
  const [run, setRun] = useState(0);
  // How the login command exited in the current run, e.g. "Exited (0)".
  const [exit, setExit] = useState<{ run: number; msg: string } | null>(null);
  const [saving, setSaving] = useState(false);
  const [callback, setCallback] = useState("");
  const [sent, setSent] = useState<string | null>(null);
  const boxRef = useRef<Box | null>(null);
  const logRef = useRef<HTMLPreElement>(null);
  const autoSaved = useRef(-1);
  const doneRef = useRef(onDone);
  doneRef.current = onDone;

  // Start the box; whatever happens, remove it when the sheet goes away.
  useEffect(() => {
    const ctl = new AbortController();
    api
      .startLoginBox(adapter, {
        signal: ctl.signal,
        onEvent: (ev) => {
          if (ev.type === "log" && ev.text)
            setLog((l) => (l + ev.text).slice(-20000));
        },
      })
      .then((ev) => {
        if (ctl.signal.aborted) return;
        if (ev?.type === "done" && ev.box) {
          boxRef.current = ev.box;
          setBox(ev.box);
        } else {
          setError(ev?.error ?? "The login box didn't start");
        }
      })
      .catch((err) => {
        if (!ctl.signal.aborted)
          setError(errText(err, "The login box didn't start"));
      });
    return () => {
      ctl.abort();
      const b = boxRef.current;
      boxRef.current = null;
      if (b) void api.removeBox(b.id).catch(() => {});
    };
  }, [adapter]);

  useEffect(() => {
    logRef.current?.scrollTo({ top: logRef.current.scrollHeight });
  }, [log]);

  const save = async () => {
    const b = boxRef.current;
    if (!b || saving) return;
    setSaving(true);
    setError(null);
    try {
      await api.captureLogin(b.id, adapter);
      boxRef.current = null;
      void api.removeBox(b.id).catch(() => {});
      doneRef.current(adapter);
    } catch (err) {
      setError(errText(err, "Failed to save the login"));
    } finally {
      setSaving(false);
    }
  };

  const onTermState = (st: PaneState) => {
    setTerm(st);
    if (st.status === "closed" && st.msg.startsWith("Exited"))
      setExit({ run, msg: st.msg });
  };
  const exited = exit?.run === run ? exit.msg : null;

  // The login finished: save it, as `hutch login` does. Once per run.
  useEffect(() => {
    if (exited === "Exited (0)" && autoSaved.current !== run) {
      autoSaved.current = run;
      void save();
    }
    // save reads refs and state it needs at call time.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [exited, run]);

  // Types into the login's terminal; set while the terminal is attached.
  const typeRef = useRef<((seq: string) => void) | null>(null);

  // A localhost redirect goes to the box's listener; anything else, such as
  // a pasted code, is typed into the login, which is easier than pasting
  // into the terminal on a phone.
  const replay = async (e: React.FormEvent) => {
    e.preventDefault();
    const b = boxRef.current;
    const text = callback.trim();
    if (!b || !text) return;
    setError(null);
    setSent(null);
    if (!/^https?:\/\//i.test(text)) {
      if (!typeRef.current) {
        setError("The login isn't running; run it again first.");
        return;
      }
      typeRef.current(text + "\r");
      setSent("Typed into the login.");
      setCallback("");
      return;
    }
    try {
      const res = await api.replayCallback(b.id, callback.trim());
      setSent(`Sent to the box (${res.status}).`);
      setCallback("");
    } catch (err) {
      setError(errText(err, "Failed to send the redirect"));
    }
  };

  const status = !box
    ? error
      ? "failed"
      : "starting"
    : exited
      ? `login ${exited.toLowerCase()}`
      : term.status === "connected"
        ? "login running"
        : term.status === "closed"
          ? term.msg.toLowerCase()
          : term.status;

  return (
    <div className="fixed inset-0 z-50 flex items-stretch justify-center bg-[var(--scrim)] sm:items-center sm:p-4">
      <div className="flex h-full w-full flex-col border-line-2 bg-surface text-ink sm:h-[88vh] sm:max-w-[960px] sm:rounded-[2px] sm:border">
        <div className="flex items-center justify-between gap-3 border-b border-line px-4 py-3">
          <div className="min-w-0">
            <h2 className="truncate text-[14px] font-semibold">
              Log in {adapter}
            </h2>
            <p className="truncate font-mono text-[11.5px] text-ink-3">
              {box ? box.id : "login box"} · {status}
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close"
            className="inline-flex h-9 w-9 items-center justify-center rounded-[2px] text-ink-2 hover:bg-surface-2 hover:text-ink"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {box ? (
          <TerminalPane
            boxId={box.id}
            thread={0}
            mode="login"
            login={adapter}
            theme={loadTheme()}
            active
            fullscreen={false}
            reconnectSeq={run}
            onCloseDrawer={() => {}}
            onToggleFullscreen={() => {}}
            onStateChange={onTermState}
            onRegisterSender={(send) => {
              typeRef.current = send;
            }}
          />
        ) : (
          <div className="flex min-h-0 flex-1 flex-col gap-3 px-4 py-4">
            <p className="text-[13px] text-ink-2">
              Starting a scratch box with {adapter} installed. Installing can
              take a minute or two.
            </p>
            <pre
              ref={logRef}
              className="min-h-0 flex-1 overflow-auto whitespace-pre-wrap break-words rounded-[2px] border border-line bg-bg p-3 font-mono text-[12px] text-ink-2"
            >
              {log || "…"}
            </pre>
          </div>
        )}

        <div className="space-y-3 border-t border-line px-4 py-3">
          {box && (
            <form
              onSubmit={replay}
              className="flex flex-col gap-2 sm:flex-row"
              autoComplete="off"
            >
              <input
                value={callback}
                onChange={(e) => setCallback(e.target.value)}
                placeholder="Paste the code, or the http://localhost:… address you were sent to"
                aria-label="Code or redirect URL"
                className="h-10 min-w-0 flex-1 rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[13px] text-ink placeholder-ink-3"
                spellCheck={false}
              />
              <button
                type="submit"
                disabled={!callback.trim()}
                className={secondaryBtn}
              >
                <Send className="h-3.5 w-3.5" />
                Send
              </button>
            </form>
          )}
          {sent && <p className="text-[12.5px] text-ink-2">{sent}</p>}
          {error && (
            <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[13px] text-err">
              {error}
            </div>
          )}
          <div className="flex flex-wrap items-center justify-between gap-2">
            <p className="text-[12px] text-ink-3">
              Saved when the login finishes. The box is removed when this
              closes.
            </p>
            <div className="flex gap-2">
              {box && (
                <button
                  type="button"
                  onClick={() => {
                    setError(null);
                    setSent(null);
                    setRun((n) => n + 1);
                  }}
                  className={secondaryBtn}
                >
                  <RefreshCw className="h-3.5 w-3.5" />
                  Run login again
                </button>
              )}
              <button
                type="button"
                onClick={() => void save()}
                disabled={!box || saving}
                className={primaryBtn}
              >
                {saving ? "Saving..." : "Save login"}
              </button>
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}
