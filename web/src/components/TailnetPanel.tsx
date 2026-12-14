import { useEffect, useState } from "react";
import { PixelCopy as Copy, PixelRefresh as RefreshCw, PixelWarning as Warning } from "./PixelIcons";
import { api, errText, type TailnetStatus } from "../lib/api";
import { copyText } from "../lib/clipboard";
import { useLoad } from "../lib/hooks";
import { tailnetSettling, viaTailnet } from "../lib/tailnet";
import { SkeletonLine, Spinner } from "./Loading";

const STATE_LABEL: Record<TailnetStatus["state"], string> = {
  off: "Off",
  starting: "Starting",
  needs_login: "Waiting for approval",
  needs_machine_auth: "Waiting for device approval",
  running: "Connected",
  stopped: "Stopped",
  error: "Error",
};

const button =
  "inline-flex h-10 items-center gap-1.5 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45";
const input =
  "mt-1.5 h-10 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink placeholder:text-ink-3 focus:border-accent focus:outline-none";

/**
 * The lead's own Tailscale node, on the Machines page (admin only): join by
 * approval link or auth key, see its state and the console's tailnet URL, and
 * leave.
 */
export function TailnetPanel({ onNotify }: { onNotify: (msg: string) => void }) {
  const [load, reload] = useLoad(() => api.tailnet(), [], "Failed to read the tailnet state");
  const st = load.data ?? null;
  const [mode, setMode] = useState<"browser" | "key">("browser");
  const [authKey, setAuthKey] = useState("");
  const [controlURL, setControlURL] = useState("");
  const [busy, setBusy] = useState<"up" | "down" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [left, setLeft] = useState(false);

  // Follow the node while it joins, or waits for approval.
  useEffect(() => {
    if (!tailnetSettling(st?.state)) return;
    const timer = window.setInterval(() => void reload(), 2000);
    return () => window.clearInterval(timer);
  }, [st?.state, reload]);

  const connect = async () => {
    setBusy("up");
    setError(null);
    try {
      const res = await api.tailnetUp({
        ...(mode === "key" && authKey.trim() ? { auth_key: authKey.trim() } : {}),
        ...(controlURL.trim() ? { control_url: controlURL.trim() } : {}),
      });
      setAuthKey("");
      if (res.state === "running") onNotify(`Joined the tailnet as ${res.dns_name || res.hostname}`);
      void reload();
    } catch (err) {
      setError(errText(err, "Failed to join the tailnet"));
    } finally {
      setBusy(null);
    }
  };

  const disconnect = async () => {
    const here = viaTailnet(window.location.hostname, st);
    const msg = here
      ? "You're using the console over this tailnet. Leaving it cuts off this page; you'll need api.listen (or an SSH tunnel) to get back. Leave the tailnet?"
      : "Leave the tailnet? The node logs out, its listeners close, and its state and auth key are deleted.";
    if (!window.confirm(msg)) return;
    setBusy("down");
    setError(null);
    try {
      await api.tailnetDown();
      onNotify("Left the tailnet");
      if (here) setLeft(true);
      else void reload();
    } catch (err) {
      // From a page on the tailnet, leaving can cut the connection before the answer.
      if (here) setLeft(true);
      else setError(errText(err, "Failed to leave the tailnet"));
    } finally {
      setBusy(null);
    }
  };

  const state = st?.state;
  const url = st?.url;
  const on = state !== undefined && state !== "off";

  return (
    <section id="machine-tailnet" className="mt-10">
      <div className="mb-4 flex flex-wrap items-end justify-between gap-4">
        <div>
          <h2 className="text-[18px] font-medium tracking-[-0.01em]">Tailscale</h2>
          <p className="mt-1 text-[13px] text-ink-2">
            The lead joins your tailnet itself, so this console, the API and previews open on your phone or laptop
            without installing Tailscale on it. You still sign in, unless your Tailscale login or tag is in
            api.tailscale_allow, which opens the console with no sign-in and refuses anyone else on the tailnet.
          </p>
        </div>
        <button type="button" className={button} disabled={load.status === "loading"} onClick={() => void reload()}>
          <RefreshCw className={`h-3.5 w-3.5 ${load.status === "loading" ? "animate-spin" : ""}`} />
          Refresh
        </button>
      </div>

      {load.status === "error" && (
        <div role="alert" className="mb-4 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-[12.5px] text-err">
          {load.error}
        </div>
      )}
      {left && (
        <div role="status" className="mb-4 rounded-[2px] border border-warn px-4 py-3 text-[12.5px] text-warn">
          The lead is leaving the tailnet; this page loses its connection. Open the console by api.listen to continue.
        </div>
      )}

      <div className="rounded-[2px] border border-line bg-surface">
        {load.status === "loading" && !st ? (
          <>
            <div className="flex items-center gap-2 border-b border-line px-5 py-3">
              <SkeletonLine width="72px" className="h-[22px]" />
              <SkeletonLine width="160px" className="h-[13px] opacity-70" />
            </div>
            <div role="status" aria-label="Loading tailnet status" className="space-y-3 px-5 py-4">
              <div className="flex items-center gap-6">
                <SkeletonLine width="72px" className="h-[12px] opacity-60" />
                <SkeletonLine width="240px" className="h-[12px]" />
              </div>
              <div className="flex items-center gap-6">
                <SkeletonLine width="72px" className="h-[12px] opacity-60" />
                <SkeletonLine width="180px" className="h-[12px]" />
              </div>
              <div className="flex items-center gap-6">
                <SkeletonLine width="72px" className="h-[12px] opacity-60" />
                <SkeletonLine width="140px" className="h-[12px]" />
              </div>
            </div>
          </>
        ) : (
        <>
        <div className="flex flex-wrap items-center gap-2 border-b border-line px-5 py-3">
          <span
            className={`rounded-[2px] border px-1.5 py-0.5 font-mono text-[11px] uppercase ${
              state === "running"
                ? "border-line-2 text-ok"
                : state === "error" || state === "stopped"
                  ? "border-err-line bg-err-bg text-err"
                  : on
                    ? "border-warn text-warn"
                    : "border-line-2 text-ink-3"
            }`}
          >
            {state ? STATE_LABEL[state] : "…"}
          </span>
          {st?.hostname && <span className="font-mono text-[12.5px] text-ink">{st.dns_name || st.hostname}</span>}
        </div>

        {st && on && (
          <dl className="grid grid-cols-[max-content_1fr] gap-x-6 gap-y-2 px-5 py-4 text-[12.5px]">
            {url && (
              <>
                <dt className="text-ink-3">Console</dt>
                <dd className="flex flex-wrap items-center gap-2">
                  <a href={url} className="break-all font-mono text-accent hover:underline">
                    {url}
                  </a>
                  <button
                    type="button"
                    aria-label="Copy tailnet URL"
                    className="inline-flex h-7 items-center rounded-[2px] border border-line-2 px-2 text-ink-2 hover:bg-surface-2"
                    onClick={() => void copyText(url).then(() => onNotify("Copied the tailnet URL"))}
                  >
                    <Copy className="h-3.5 w-3.5" />
                  </button>
                  {url.startsWith("http:") && (
                    <span className="basis-full text-[12px] text-ink-3">
                      Phone notifications need HTTPS: turn on MagicDNS and HTTPS certificates in your tailnet&apos;s
                      admin console, and the console is also served at https://{st.dns_name || "<name>"}/.
                    </span>
                  )}
                </dd>
              </>
            )}
            {st.ips && st.ips.length > 0 && (
              <>
                <dt className="text-ink-3">Addresses</dt>
                <dd className="break-all font-mono text-ink-2">{st.ips.join(", ")}</dd>
              </>
            )}
            {st.control_url && (
              <>
                <dt className="text-ink-3">Control</dt>
                <dd className="break-all font-mono text-ink-2">{st.control_url}</dd>
              </>
            )}
            <dt className="text-ink-3">Auth key</dt>
            <dd className="text-ink-2">{st.auth_key_stored ? "Stored, sealed" : "None (approved in a browser)"}</dd>
            {st.error && (
              <>
                <dt className="text-ink-3">Error</dt>
                <dd className="break-words text-err">{st.error}</dd>
              </>
            )}
          </dl>
        )}

        {st?.state === "needs_login" && (
          <div className="flex flex-wrap items-center gap-3 border-t border-line px-5 py-3 text-[12.5px]">
            {st.auth_url ? (
              <>
                <a
                  href={st.auth_url}
                  target="_blank"
                  rel="noopener noreferrer"
                  className="inline-flex h-10 items-center rounded-[2px] bg-cta px-4 font-medium text-cta-ink hover:bg-cta-hover"
                >
                  Approve in Tailscale
                </a>
                <span className="inline-flex items-center gap-2 text-ink-2">
                  <Spinner />
                  Waiting for you to approve {st.hostname}…
                </span>
              </>
            ) : (
              <span className="inline-flex items-center gap-2 text-ink-2">
                <Spinner />
                Getting an approval link…
              </span>
            )}
          </div>
        )}
        {st?.state === "needs_machine_auth" && (
          <div className="border-t border-line px-5 py-3 text-[12.5px] text-ink-2">
            Approve {st.hostname} in your tailnet's admin console (device approval is on).
          </div>
        )}

        {st && !on && (
          <form
            className="space-y-3 px-5 py-4"
            onSubmit={(e) => {
              e.preventDefault();
              void connect();
            }}
          >
            <fieldset className="flex flex-wrap gap-4 text-[12.5px]">
              <legend className="sr-only">How to join</legend>
              <label className="inline-flex items-center gap-2">
                <input type="radio" name="tailnet-mode" checked={mode === "browser"} onChange={() => setMode("browser")} />
                Approve in a browser
              </label>
              <label className="inline-flex items-center gap-2">
                <input type="radio" name="tailnet-mode" checked={mode === "key"} onChange={() => setMode("key")} />
                Auth key
              </label>
            </fieldset>
            {mode === "key" && (
              <div className="max-w-[480px]">
                <label htmlFor="tailnet-auth-key" className="block text-[11.5px] font-medium text-ink-2">
                  Auth key (stored sealed, never shown again)
                </label>
                <input
                  id="tailnet-auth-key"
                  type="password"
                  autoComplete="off"
                  value={authKey}
                  onChange={(e) => setAuthKey(e.target.value)}
                  placeholder="tskey-auth-…"
                  className={input}
                />
              </div>
            )}
            <details className="max-w-[480px] text-[12.5px]">
              <summary className="w-fit cursor-pointer text-ink-2">Headscale</summary>
              <label htmlFor="tailnet-control-url" className="mt-2 block text-[11.5px] font-medium text-ink-2">
                Control URL (empty for Tailscale)
              </label>
              <input
                id="tailnet-control-url"
                type="url"
                value={controlURL}
                onChange={(e) => setControlURL(e.target.value)}
                placeholder="https://headscale.example.com"
                className={input}
              />
            </details>
            <button
              type="submit"
              disabled={busy !== null || (mode === "key" && !authKey.trim())}
              className="h-10 rounded-[2px] bg-cta px-4 text-[12.5px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-60"
            >
              {busy === "up" ? "Joining…" : "Connect"}
            </button>
          </form>
        )}

        {st && on && (
          <div className="flex flex-wrap items-center justify-between gap-3 border-t border-line px-5 py-3">
            {viaTailnet(window.location.hostname, st) ? (
              <span className="inline-flex items-center gap-1.5 text-[12.5px] text-warn">
                <Warning className="h-3.5 w-3.5" />
                You're on this page over the tailnet.
              </span>
            ) : (
              <span />
            )}
            <button
              type="button"
              disabled={busy !== null}
              onClick={() => void disconnect()}
              className="inline-flex h-10 items-center rounded-[2px] border border-err-line bg-err-bg px-3.5 text-[12.5px] text-err disabled:opacity-60"
            >
              {busy === "down" ? "Leaving…" : "Disconnect"}
            </button>
          </div>
        )}

        {error && (
          <div role="alert" className="border-t border-line px-5 py-3 text-[12.5px] text-err">
            {error}
          </div>
        )}
        </>
        )}
      </div>
    </section>
  );
}
