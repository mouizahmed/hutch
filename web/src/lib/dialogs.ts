import { useCallback, useEffect, useRef, useState } from "react";
import { errText } from "./api";
import { type Message, toasts } from "./toasts";

/** useDialog is the dialog a page has open. Each show is a new one, also while
 * the last still works in the background. */
export function useDialog<T>() {
  const [open, setOpen] = useState<{ value: T; key: number } | null>(null);
  const show = useCallback((value: T) => setOpen((was) => ({ value, key: (was?.key ?? 0) + 1 })), []);
  const close = useCallback(() => setOpen(null), []);
  return { value: open?.value ?? null, key: open?.key, show, close };
}

/** A refusal this soon finds the user still at the dialog. */
const SOON_MS = 1500;

/** useBackground runs a dialog's work with the dialog out of the way and a toast
 * in its place. A dialog renders nothing while hidden; if the work fails, it can
 * be shown again as it was, with the error. */
export function useBackground(onClose: () => void) {
  const [hidden, setHidden] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const close = useRef(onClose);
  const mounted = useRef(false);
  useEffect(() => {
    close.current = onClose;
  });
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  const run = useCallback(async (doing: string, failed: string, work: () => Promise<Message | undefined>) => {
    const began = Date.now();
    setError(null);
    setHidden(true);
    const running = toasts.add({ text: doing, running: true });
    try {
      const done = await work();
      if (done) toasts.add(done, { timeout: done.action ? 15_000 : 5000 });
      if (mounted.current) close.current();
    } catch (err) {
      const why = errText(err, failed);
      setError(why);
      if (!mounted.current) {
        toasts.add({ text: `${failed}: ${why}` });
      } else if (Date.now() - began < SOON_MS) {
        setHidden(false);
      } else {
        let shown = false;
        const show = () => {
          shown = true;
          setHidden(false);
        };
        toasts.add(
          { text: `${failed}: ${why}`, action: { label: "Show", onPress: show } },
          { onClose: () => !shown && mounted.current && close.current() },
        );
      }
    } finally {
      toasts.close(running);
    }
  }, []);

  return { hidden, error, setError, run };
}
