import { useCallback, useEffect, useRef, useState, type DependencyList } from "react";
import { api, errText, type CredentialProfile } from "./api";
import type { ProfileModels } from "./models";
import { modalKeyDown, openModal } from "./modals";

/** Load is data being fetched: loading (keeping what a reload replaces),
 * failed (likewise), or ready. */
export type Load<T> =
  | { status: "loading"; data?: T | undefined }
  | { status: "error"; error: string; data?: T | undefined }
  | { status: "ready"; data: T };

const kept = new Map<string, unknown>();

/** useLoad fetches when the component mounts and when deps change; reload
 * fetches again, and put shows what a change answered with. A failure shows as fallback when it has no message. With keepAs,
 * the last result shows while the next visit's loads, until the page is reloaded. */
export function useLoad<T>(
  fetch: () => Promise<T>,
  deps: DependencyList,
  fallback: string,
  keepAs?: string,
): [Load<T>, () => Promise<void>, (data: T) => void] {
  const [load, setLoad] = useState<Load<T>>(() => ({ status: "loading", data: keepAs ? (kept.get(keepAs) as T | undefined) : undefined }));
  const fetchRef = useRef(fetch);
  fetchRef.current = fetch;
  const seq = useRef(0);
  const reload = useCallback(async () => {
    const n = ++seq.current;
    setLoad((l) => ({ status: "loading", data: l.data }));
    try {
      const data = await fetchRef.current();
      if (n !== seq.current) return;
      if (keepAs) kept.set(keepAs, data);
      setLoad({ status: "ready", data });
    } catch (err) {
      if (n === seq.current) setLoad((l) => ({ status: "error", error: errText(err, fallback), data: l.data }));
    }
  }, [fallback, keepAs]);
  const put = useCallback(
    (data: T) => {
      seq.current++;
      if (keepAs) kept.set(keepAs, data);
      setLoad({ status: "ready", data });
    },
    [keepAs],
  );
  useEffect(() => {
    void reload();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
  return [load, reload, put];
}

/** useProfiles is the credential profiles: null while loading, none when the caller can't list them. */
export function useProfiles(refreshSeq?: number): CredentialProfile[] | null {
  const [profiles, setProfiles] = useState<CredentialProfile[] | null>(null);
  useEffect(() => {
    let live = true;
    api.listProfiles().then(
      (res) => live && setProfiles(res.profiles),
      () => live && setProfiles([]),
    );
    return () => {
      live = false;
    };
  }, [refreshSeq]);
  return profiles;
}

/** The signed-in accounts' names, the main one first. */
export const mainFirst = ({ main, accounts }: { main: string; accounts: { login: string }[] }) =>
  accounts.map((a) => a.login).sort((a, b) => Number(b === main) - Number(a === main));

/** useGitHubLogins is the signed-in GitHub accounts' names, the main one first, or none while loading or when the caller can't list them. */
export function useGitHubLogins(): string[] {
  const [logins, setLogins] = useState<string[]>([]);
  useEffect(() => {
    let live = true;
    api.listGitHubAccounts().then(
      (res) => live && setLogins(mainFirst(res)),
      () => undefined,
    );
    return () => {
      live = false;
    };
  }, []);
  return logins;
}

/** useProfileModels is the providers and models a credential profile (the default
 * one when unset) offers its agents; what the caller can't list is left out. */
export function useProfileModels(profile?: string): ProfileModels {
  const key = profile ?? "";
  const none = { agents: [], providers: [], models: null };
  const [state, setState] = useState<ProfileModels & { profile: string }>({ profile: key, ...none });
  useEffect(() => {
    let live = true;
    const put = (part: Partial<ProfileModels>) => live && setState((s) => ({ ...(s.profile === key ? s : { profile: key, ...none }), ...part }));
    api.listAgents(key || undefined).then((agents) => put({ agents }), () => undefined);
    api.listProviders(key).then((res) => put({ providers: res.providers }), () => undefined);
    api.listModels(key || undefined).then((models) => put({ models }), () => put({ models: { providers: [], lists: [] } }));
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- none is always empty
  }, [key]);
  return state.profile === key ? state : none;
}

/** useProfileAgents is the agents signed in to in a credential profile (the
 * default one when unset), its default agent first: what a box in it can start.
 * null while loading. */
export function useProfileAgents(profile?: string): string[] | null {
  const [state, setState] = useState<{ profile: string; agents: string[] } | null>(null);
  const key = profile ?? "";
  useEffect(() => {
    let live = true;
    api.listAgents(key || undefined).then(
      (list) => {
        const agents = list
          .filter((a) => a.authenticated)
          .sort((a, b) => Number(!!b.default) - Number(!!a.default))
          .map((a) => a.name);
        if (live) setState({ profile: key, agents });
      },
      () => live && setState({ profile: key, agents: [] }),
    );
    return () => {
      live = false;
    };
  }, [key]);
  // Never another profile's while this one's load.
  return state?.profile === key ? state.agents : null;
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

// One listener for every modal, ahead of the page's own (capture), so Escape
// closes the newest modal and nothing underneath.
window.addEventListener("keydown", modalKeyDown, true);

/** useOpenModal has Escape close a modal while it's up, unless it handles the key itself. */
export function useOpenModal(onClose: () => void, enabled = true) {
  const close = useRef(onClose);
  useEffect(() => {
    close.current = onClose;
  });
  useEffect(() => (enabled ? openModal(() => close.current()) : undefined), [enabled]);
}
