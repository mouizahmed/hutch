import { useCallback, useEffect, useRef, useState, type DependencyList } from "react";
import { errText } from "./api";

/** Load is data being fetched: loading (keeping what a reload replaces),
 * failed (likewise), or ready. */
export type Load<T> =
  | { status: "loading"; data?: T | undefined }
  | { status: "error"; error: string; data?: T | undefined }
  | { status: "ready"; data: T };

/** useLoad fetches when the component mounts and when deps change; reload
 * fetches again. A failure shows as fallback when it has no message. */
export function useLoad<T>(fetch: () => Promise<T>, deps: DependencyList, fallback: string): [Load<T>, () => Promise<void>] {
  const [load, setLoad] = useState<Load<T>>({ status: "loading" });
  const fetchRef = useRef(fetch);
  fetchRef.current = fetch;
  const seq = useRef(0);
  const reload = useCallback(async () => {
    const n = ++seq.current;
    setLoad((l) => ({ status: "loading", data: l.data }));
    try {
      const data = await fetchRef.current();
      if (n === seq.current) setLoad({ status: "ready", data });
    } catch (err) {
      if (n === seq.current) setLoad((l) => ({ status: "error", error: errText(err, fallback), data: l.data }));
    }
  }, [fallback]);
  useEffect(() => {
    void reload();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
  return [load, reload];
}

/** useAction runs an action that can fail: busy while it runs, and its error
 * until the next run. run resolves to whether the action succeeded. */
export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const run = useCallback(async (fallback: string, action: () => Promise<void>): Promise<boolean> => {
    setBusy(true);
    setError(null);
    try {
      await action();
      return true;
    } catch (err) {
      setError(errText(err, fallback));
      return false;
    } finally {
      setBusy(false);
    }
  }, []);
  return { busy, error, setError, run };
}
