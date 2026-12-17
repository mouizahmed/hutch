import { useEffect, useRef, useState } from "react";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import {
  PixelCopy as Copy,
  PixelExternalLink as ExternalLink,
} from "./PixelIcons";
import { copyText } from "../lib/clipboard";
import {
  api,
  APIError,
  type AuthEntry,
  type OAuthAdapter,
  type OAuthStart,
  type OAuthStartBody,
  errText,
} from "../lib/api";
import { SkeletonLine, Spinner } from "./Loading";

const field =
  "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
const label = "mb-1.5 block text-[11.5px] font-medium text-ink-2";
const secondaryBtn =
  "inline-flex h-11 items-center justify-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink";
const primaryBtn =
  "inline-flex h-11 items-center justify-center gap-1.5 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45";

/** Links from a provider are shown only when they are plain web links. */
function webLink(raw?: string): string | null {
  if (!raw) return null;
  try {
    const u = new URL(raw);
    return u.protocol === "https:" || u.protocol === "http:" ? u.href : null;
  } catch {
    return null;
  }
}


/**
 * Logs an adapter in: hutchd talks to the provider and seals the token, so no
 * box is involved. Device Flow shows a code to approve and hutchd waits for
 * it; PKCE takes the pasted code or redirect URL. An adapter that declares no
 * OAuth can be given the settings here, or an API key instead.
 */
export function OAuthLoginModal({
  initialAdapter,
  profile,
  onClose,
  onDone,
}: {
  initialAdapter?: string | undefined;
  /** The credential profile the login goes in; none for a GitHub account. */
  profile?: string | undefined;
  onClose: () => void;
  /** The login saved. */
  onDone: (entry: AuthEntry) => void;
}) {
  const [adapters, setAdapters] = useState<OAuthAdapter[] | null>(null);
  const [adapter, setAdapter] = useState(initialAdapter ?? "");
  const [advanced, setAdvanced] = useState(false);
  const [flow, setFlow] = useState<"device" | "pkce">("device");
  const [clientID, setClientID] = useState("");
  const [deviceURL, setDeviceURL] = useState("");
  const [authURL, setAuthURL] = useState("");
  const [tokenURL, setTokenURL] = useState("");
  const [redirectURI, setRedirectURI] = useState("");
  const [scope, setScope] = useState("");
  const [start, setStart] = useState<OAuthStart | null>(null);
  const [callback, setCallback] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [copied, setCopied] = useState(false);
  // The login in progress, so closing the dialog can cancel it.
  const pending = useRef<string | null>(null);
  const doneRef = useRef(onDone);
  doneRef.current = onDone;

  useEffect(() => {
    let live = true;
    api
      .oauthAdapters()
      .then((list) => {
        if (!live) return;
        // GitHub signs in to an account, from its own list, and the rest
        // into a profile.
        list = list.filter((a) => (a.name === "gh") === (initialAdapter === "gh"));
        setAdapters(list);
        setAdapter((cur) => {
          if (cur && list.some((a) => a.name === cur)) return cur;
          return (list.find((a) => a.flow) ?? list.at(0))?.name ?? "";
        });
      })
      .catch(
        (err: unknown) => live && setError(errText(err, "Failed to list adapters")),
      );
    return () => {
      live = false;
      if (pending.current)
        void api.cancelOAuth(pending.current).catch(() => {});
    };
  }, [initialAdapter]);

  const info = adapters?.find((a) => a.name === adapter);
  const declared = info?.flow;
  const needsSettings = !!adapters && !declared;
  const showSettings = advanced || needsSettings;
  const effectiveFlow = (showSettings ? flow : declared) as
    "device" | "pkce" | undefined;

  useEffect(() => {
    if (declared === "device" || declared === "pkce") setFlow(declared);
  }, [declared]);

  // Device Flow: hutchd polls the provider; ask it for the outcome.
  useEffect(() => {
    if (!start || start.flow !== "device") return;
    let live = true;
    const tick = async () => {
      try {
        const st = await api.oauthStatus(start.session_id);
        if (!live || st.state === "pending") return;
        pending.current = null;
        if (st.state === "done" && st.entry) doneRef.current(st.entry);
        else {
          setError(st.error ?? "The login failed");
          setStart(null);
        }
      } catch (err) {
        if (!live) return;
        if (err instanceof APIError && err.status === 404) {
          pending.current = null;
          setError(err.message);
          setStart(null);
        }
      }
    };
    const id = window.setInterval(() => void tick(), 2000);
    return () => {
      live = false;
      window.clearInterval(id);
    };
  }, [start]);

  const begin = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    if (!adapter || busy) return;
    setBusy(true);
    setError(null);
    const body: OAuthStartBody = {
      adapter,
      profile,
    };
    if (showSettings) {
      const opt = (v: string) => v.trim() || undefined;
      Object.assign(body, {
        flow,
        client_id: opt(clientID),
        token_url: opt(tokenURL),
        scope: opt(scope),
        ...(flow === "device"
          ? { device_url: opt(deviceURL) }
          : { auth_url: opt(authURL), redirect_uri: opt(redirectURI) }),
      });
    }
    try {
      const res = await api.startOAuth(body);
      pending.current = res.session_id;
      setCallback("");
      setStart(res);
    } catch (err) {
      setError(errText(err, "Failed to start the login"));
    } finally {
      setBusy(false);
    }
  };

  const finish = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    if (!start || !callback.trim() || busy) return;
    setBusy(true);
    setError(null);
    try {
      const entry = await api.completeOAuth(start.session_id, callback.trim());
      pending.current = null;
      onDone(entry);
    } catch (err) {
      setError(errText(err, "Failed to finish the login"));
      if (err instanceof APIError && err.status !== 400) {
        // The code was used or the login expired: start over.
        pending.current = null;
        setStart(null);
      }
    } finally {
      setBusy(false);
    }
  };

  const restart = () => {
    if (pending.current) void api.cancelOAuth(pending.current).catch(() => {});
    pending.current = null;
    setStart(null);
    setError(null);
  };

  const target = profile ? `${adapter} in ${profile}` : "to a GitHub account";
  const errorBox = error && (
    <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12.5px] text-err">
      {error}
    </div>
  );

  if (start?.flow === "device") {
    const link =
      webLink(start.verification_uri_complete) ??
      webLink(start.verification_uri);
    const shown = webLink(start.verification_uri) ?? link;
    return (
      <ModalFrame
        title={`Log in ${target}`}
        footerHint="hutch auth login"
        onClose={onClose}
      >
        <div className="space-y-4">
          <p className="text-[12.5px] text-ink-2">
            Open the page below, sign in, and enter this code. hutchd waits for
            the approval and seals the login; this dialog closes by itself.
            {!profile && " GitHub uses the account your browser is signed in to: switch there first to add another."}
          </p>
          <div className="flex items-center justify-between gap-3 rounded-[2px] border border-line-2 bg-bg px-4 py-3">
            <span
              className="font-mono text-[26px] tracking-[0.12em] text-ink"
              data-testid="oauth-user-code"
            >
              {start.user_code}
            </span>
            <button
              type="button"
              onClick={() =>
                void copyText(start.user_code ?? "").then(() => {
                  setCopied(true);
                  window.setTimeout(() => setCopied(false), 1500);
                })
              }
              className="inline-flex h-9 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink-2 hover:border-line-strong hover:text-ink"
            >
              <Copy className="h-5 w-5" />
              {copied ? "Copied" : "Copy"}
            </button>
          </div>
          {link ? (
            <a
              href={link}
              target="_blank"
              rel="noopener noreferrer"
              className={`${primaryBtn} w-full`}
            >
              <ExternalLink className="h-5 w-5" />
              Open{" "}
              {shown
                ? new URL(shown).host +
                  new URL(shown).pathname.replace(/\/$/, "")
                : "the sign-in page"}
            </a>
          ) : (
            <p className="text-[12.5px] text-err">
              The provider sent no usable sign-in link.
            </p>
          )}
          <p className="flex items-center gap-2 text-[12.5px] text-ink-3">
            <Spinner className="text-ok-dot" />
            Waiting for approval · expires{" "}
            {new Date(start.expires_at).toLocaleTimeString([], {
              hour: "2-digit",
              minute: "2-digit",
            })}
          </p>
          {errorBox}
          <div className="flex justify-end">
            <button type="button" onClick={onClose} className={secondaryBtn}>
              Cancel
            </button>
          </div>
        </div>
      </ModalFrame>
    );
  }

  if (start?.flow === "pkce") {
    const link = webLink(start.authorize_url);
    return (
      <ModalFrame
        title={`Log in ${target}`}
        footerHint="hutch auth login"
        onClose={onClose}
      >
        <form onSubmit={(e) => void finish(e)} className="space-y-4" autoComplete="off">
          <p className="text-[12.5px] text-ink-2">
            Sign in on the provider's page, then paste the code it shows you
            here. If it sends you to an address that doesn't load instead, paste
            that whole address from the address bar.
          </p>
          {link ? (
            <a
              href={link}
              target="_blank"
              rel="noopener noreferrer"
              className={`${primaryBtn} w-full`}
            >
              <ExternalLink className="h-5 w-5" />
              Open {new URL(link).host}
            </a>
          ) : (
            <p className="text-[12.5px] text-err">
              The provider sent no usable sign-in link.
            </p>
          )}
          <div>
            <label className={label} htmlFor="oauth-callback">
              Code or redirect address
            </label>
            <input
              id="oauth-callback"
              value={callback}
              onChange={(e) => setCallback(e.target.value)}
              placeholder="Paste the code"
              className={field}
              spellCheck={false}
              autoFocus
            />
          </div>
          {errorBox}
          <div className="flex justify-end gap-2">
            <button type="button" onClick={restart} className={secondaryBtn}>
              Back
            </button>
            <button
              type="submit"
              disabled={!callback.trim() || busy}
              className={primaryBtn}
            >
              {busy ? "Sealing..." : "Finish login"}
            </button>
          </div>
        </form>
      </ModalFrame>
    );
  }

  return (
    <ModalFrame
      title="Log in"
      footerHint={`hutch login ${adapter}`}
      onClose={onClose}
    >
      <form onSubmit={(e) => void begin(e)} className="space-y-4" autoComplete="off">
        <p className="text-[12.5px] text-ink-2">
          hutchd signs in to the provider itself and seals the token; boxes only
          ever get a placeholder.
        </p>
        <div className="grid gap-4 sm:grid-cols-2">
          <div>
            <label className={label}>Adapter</label>
            {adapters ? (
              <PixelSelect
                value={adapter}
                onChange={(v) => {
                  setAdapter(v);
                  setAdvanced(false);
                }}
                ariaLabel="Adapter"
                options={adapters.map((a) => ({
                  value: a.name,
                  label: a.flow
                    ? `${a.name} · ${a.flow}`
                    : `${a.name} · settings needed`,
                }))}
              />
            ) : (
              <div className={`${field} flex items-center`}>
                <SkeletonLine width="40%" className="skeleton-appear" />
              </div>
            )}
          </div>
          {profile && (
            <div>
              <span className={label}>Profile</span>
              <div className={`${field} flex items-center text-ink-2`}>{profile}</div>
            </div>
          )}
        </div>
        {needsSettings && (
          <p className="text-[12.5px] text-ink-2">
            {adapter} has no OAuth settings of its own. Fill them in below, or
            add an API key for it instead.
          </p>
        )}
        {!needsSettings && (
          <button
            type="button"
            onClick={() => setAdvanced((v) => !v)}
            className="text-[12.5px] text-ink-2 underline decoration-line-2 underline-offset-4 hover:text-ink"
          >
            {advanced
              ? "Use the adapter's OAuth settings"
              : "Override OAuth settings"}
          </button>
        )}
        {showSettings && (
          <div className="space-y-4 rounded-[2px] border border-line px-4 py-4">
            <div className="grid gap-4 sm:grid-cols-2">
              <div>
                <label className={label}>Flow</label>
                <PixelSelect
                  value={flow}
                  onChange={setFlow}
                  ariaLabel="Flow"
                  options={[
                    { value: "device", label: "device" },
                    { value: "pkce", label: "pkce" },
                  ]}
                />
              </div>
              <div>
                <label className={label} htmlFor="oauth-client">
                  Client ID
                </label>
                <input
                  id="oauth-client"
                  value={clientID}
                  onChange={(e) => setClientID(e.target.value)}
                  className={field}
                />
              </div>
            </div>
            {flow === "device" ? (
              <div>
                <label className={label} htmlFor="oauth-device">
                  Device authorization URL
                </label>
                <input
                  id="oauth-device"
                  value={deviceURL}
                  onChange={(e) => setDeviceURL(e.target.value)}
                  placeholder="https://"
                  className={field}
                  inputMode="url"
                />
              </div>
            ) : (
              <>
                <div>
                  <label className={label} htmlFor="oauth-auth">
                    Authorization URL
                  </label>
                  <input
                    id="oauth-auth"
                    value={authURL}
                    onChange={(e) => setAuthURL(e.target.value)}
                    placeholder="https://"
                    className={field}
                    inputMode="url"
                  />
                </div>
                <div>
                  <label className={label} htmlFor="oauth-redirect">
                    Redirect URI
                  </label>
                  <input
                    id="oauth-redirect"
                    value={redirectURI}
                    onChange={(e) => setRedirectURI(e.target.value)}
                    placeholder="http://127.0.0.1:1455/callback"
                    className={field}
                    inputMode="url"
                  />
                </div>
              </>
            )}
            <div>
              <label className={label} htmlFor="oauth-token">
                Token URL
              </label>
              <input
                id="oauth-token"
                value={tokenURL}
                onChange={(e) => setTokenURL(e.target.value)}
                placeholder="https://"
                className={field}
                inputMode="url"
              />
            </div>
            <div>
              <label className={label} htmlFor="oauth-scope">
                Scope (optional)
              </label>
              <input
                id="oauth-scope"
                value={scope}
                onChange={(e) => setScope(e.target.value)}
                className={field}
              />
            </div>
            {!needsSettings && (
              <p className="text-[11.5px] text-ink-3">
                Blank fields keep the adapter's value.
              </p>
            )}
          </div>
        )}
        {errorBox}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className={secondaryBtn}>
            Cancel
          </button>
          <button
            type="submit"
            disabled={!adapter || busy || !effectiveFlow}
            className={primaryBtn}
          >
            {busy ? "Starting..." : "Start login"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
