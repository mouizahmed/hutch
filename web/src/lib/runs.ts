import { useCallback, useEffect, useMemo, useState } from "react";
import { api, APIError, errText, type HeadlessEvent, type Run } from "./api";
import { conversations } from "./run";

// The conversation last open in each box, so the panel comes back to it.
const lastOpen = new Map<string, string>();

/** A box's agent runs, and the conversation open among them: what it said is read, and followed while it runs. */
export function useRuns(box: string, onEnded: () => void) {
  const [runs, setRuns] = useState<Run[] | null>(null);
  const [events, setEvents] = useState<Partial<Record<string, HeadlessEvent[]>>>({});
  const [open, setOpenState] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const setOpen = useCallback(
    (conversation: string | null) => {
      if (conversation) lastOpen.set(box, conversation);
      else lastOpen.delete(box);
      setOpenState(conversation);
      setError(null);
    },
    [box],
  );

  useEffect(() => {
    let left = false;
    api.listRuns(box).then(
      (list) => {
        if (left) return;
        setRuns((now) => [...(now ?? []).filter((r) => !list.some((l) => l.id === r.id)), ...list]);
        // One under way is what you came back for.
        const at = list.find((r) => r.state === "running")?.conversation ?? lastOpen.get(box);
        if (at && list.some((r) => r.conversation === at)) setOpenState((now) => now ?? at);
      },
      (e: unknown) => {
        if (left) return;
        setRuns((now) => now ?? []);
        setError(errText(e, "Failed to list the earlier prompts"));
      },
    );
    return () => {
      left = true;
    };
  }, [box]);

  const all = useMemo(() => conversations(runs ?? []), [runs]);
  const conversation = useMemo(() => all.find((c) => c[0]?.conversation === open) ?? [], [all, open]);

  const put = useCallback((r: Run) => {
    if (r.events) setEvents((now) => ({ ...now, [r.id]: r.events }));
    setRuns((now) => ((now ?? []).some((x) => x.id === r.id) ? (now ?? []).map((x) => (x.id === r.id ? r : x)) : [r, ...(now ?? [])]));
  }, []);

  // The ended ones not read yet, as one value for the effect.
  const unread = conversation.filter((r) => r.state !== "running" && !events[r.id]).map((r) => r.id).join(" ");
  useEffect(() => {
    if (!unread) return;
    let left = false;
    for (const id of unread.split(" ")) {
      api.getRun(box, id).then(
        (r) => !left && put(r),
        (e: unknown) => !left && setError(errText(e, "Failed to read the conversation")),
      );
    }
    return () => {
      left = true;
    };
  }, [box, unread, put]);

  const running = conversation.find((r) => r.state === "running")?.id;
  useEffect(() => {
    if (!running) return;
    const ctrl = new AbortController();
    const left = () => ctrl.signal.aborted;
    const follow = async () => {
      while (!left()) {
        const seen: HeadlessEvent[] = [];
        try {
          await api.followRun(box, running, ctrl.signal, (ev) => {
            seen.push(ev);
            setEvents((now) => ({ ...now, [running]: [...seen] }));
          });
          const r = await api.getRun(box, running);
          if (left()) return;
          if (r.state !== "running") {
            put(r);
            onEnded();
            return;
          }
        } catch (e) {
          // A refusal won't change by asking again. Anything else: the
          // connection went and the run goes on.
          if (e instanceof APIError && [401, 403, 404].includes(e.status)) {
            if (!left()) setError(errText(e));
            return;
          }
        }
        await new Promise((ok) => setTimeout(ok, 1500));
      }
    };
    void follow();
    return () => ctrl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps -- onEnded is new on every render of the page
  }, [box, running, put]);

  return { loaded: runs !== null, all, conversation, events, running, error, setError, open, setOpen, put };
}
