import { useState } from "react";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { api, type AuthEntry, type Provider } from "../lib/api";
import { useAction } from "../lib/hooks";
import { LineSpinner } from "./Loading";
import { PixelCheck as Check, PixelClose as Close, PixelPlus as Plus } from "./PixelIcons";

const field =
  "ui-field w-full border border-line-2 bg-bg px-3.5 font-mono text-ink placeholder-ink-3";
const label = "mb-1.5 block text-ui-meta font-medium text-ink-2";

/**
 * Adds a custom provider with its key, in a credential profile, on hutchd.
 * Boxes only ever get a placeholder; the proxy swaps the real key in on the way
 * out. Known keys (an agent's or GitHub's) are typed inline
 * on their row instead (InlineKeyInput), since their target is fixed.
 */
export function SealAuthModal({
  profile,
  initialProtocol = "openai",
  onClose,
  onSealed,
}: {
  profile: string;
  initialProtocol?: "anthropic" | "openai" | "http";
  onClose: () => void;
  onSealed: (entry: Provider) => void;
}) {
  const isHTTP = initialProtocol === "http";
  const [name, setName] = useState("");
  const [protocol, setProtocol] = useState<"anthropic" | "openai" | "http">(initialProtocol);
  const [baseURL, setBaseURL] = useState("");
  const [header, setHeader] = useState("");
  const [env, setEnv] = useState("");
  const [key, setKey] = useState("");
  const { busy: submitting, error, run } = useAction();

  const target = name.trim();
  const ready = !!target && key.trim().length > 0 && baseURL.trim().length > 0;

  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!ready || submitting) return;
    await run("Failed to seal the key", async () => {
      const entry = await api.addProvider({
        name: target,
        profile,
        kind: "provider",
        api_key: key.trim(),
        base_url: baseURL.trim(),
        protocol,
        header: header.trim() || undefined,
        env: isHTTP ? env.trim() || undefined : undefined,
      });
      setKey("");
      onSealed(entry);
    });
  };

  return (
    <ModalFrame
      title={isHTTP ? `Add an HTTP API to ${profile}` : `Add a custom provider to ${profile}`}
      footerHint={
        isHTTP
          ? `hutch auth provider add --protocol http --profile ${profile}`
          : `hutch auth provider add --profile ${profile}`
      }
      onClose={onClose}
    >
      <form onSubmit={(e) => void submit(e)} className="space-y-4" autoComplete="off">
        <p className="text-ui-body text-ink-2">
          {isHTTP
            ? "A non-LLM HTTPS API such as Stripe or Resend. Boxes granted this profile get a placeholder env var and <NAME>_BASE_URL; the proxy swaps the real key in only for the base URL's host."
            : "An OpenAI- or Anthropic-compatible endpoint, such as OpenRouter or a LiteLLM gateway. Start an agent on it with --provider. The key is sealed on hutchd and never shown again; boxes get a placeholder, and the proxy swaps the real key in only for the base URL's host."}
        </p>
        <div>
          <label className={label} htmlFor="auth-name">
            Name
          </label>
          <input
            id="auth-name"
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={isHTTP ? "stripe" : "openrouter"}
            className={field}
            autoFocus
          />
        </div>
        {isHTTP ? (
          <div>
            <label className={label} htmlFor="auth-url">
              Base URL
            </label>
            <input
              id="auth-url"
              value={baseURL}
              onChange={(e) => setBaseURL(e.target.value)}
              placeholder="e.g. https://api.stripe.com"
              className={field}
              inputMode="url"
            />
          </div>
        ) : (
          <div className="grid gap-4 sm:grid-cols-[160px_minmax(0,1fr)]">
            <div>
              <label className={label}>Protocol</label>
              <PixelSelect
                value={protocol === "http" ? "openai" : protocol}
                onChange={setProtocol}
                ariaLabel="Protocol"
                options={[
                  { value: "openai", label: "openai" },
                  { value: "anthropic", label: "anthropic" },
                ]}
              />
            </div>
            <div>
              <label className={label} htmlFor="auth-url">
                Base URL
              </label>
              <input
                id="auth-url"
                value={baseURL}
                onChange={(e) => setBaseURL(e.target.value)}
                placeholder="e.g. https://openrouter.ai/api/v1"
                className={field}
                inputMode="url"
              />
            </div>
          </div>
        )}
        <div className={isHTTP ? "grid gap-4 sm:grid-cols-2" : ""}>
          <div>
            <label className={label} htmlFor="auth-header">
              {isHTTP ? "Auth header (optional)" : "Extra auth header (optional)"}
            </label>
            <input
              id="auth-header"
              value={header}
              onChange={(e) => setHeader(e.target.value)}
              placeholder={isHTTP ? "Authorization" : "X-Api-Key"}
              className={field}
            />
          </div>
          {isHTTP && (
            <div>
              <label className={label} htmlFor="auth-env">
                Env name (optional)
              </label>
              <input
                id="auth-env"
                value={env}
                onChange={(e) => setEnv(e.target.value)}
                placeholder={target ? `${target.toUpperCase().replace(/[-.]/g, "_")}_API_KEY` : "STRIPE_API_KEY"}
                className={field}
              />
            </div>
          )}
        </div>
        <div>
          <label className={label} htmlFor="auth-key">
            API key
          </label>
          <input
            id="auth-key"
            type="password"
            value={key}
            onChange={(e) => setKey(e.target.value)}
            className={field}
            autoComplete="new-password"
            spellCheck={false}
          />
        </div>
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-body text-err">
            {error}
          </div>
        )}
        <div className="flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="ui-button border border-line-2 px-4 text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={!ready || submitting}
            className="ui-button-primary px-4 disabled:opacity-45"
          >
            {submitting ? "Sealing..." : isHTTP ? "Add HTTP API" : "Add provider"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

/**
 * InlineKeyInput is a row's "+": a password field with ✓ and ✕, for a key
 * whose target the row already fixes (an agent's key or key slot, or a GitHub
 * token). seal sends it.
 */
export function InlineKeyInput<T = AuthEntry>({
  label: what,
  seal,
  onSealed,
  open: controlledOpen,
  onOpenChange,
  fill,
}: {
  /** What the key is for, for the field's label. */
  label: string;
  seal: (key: string) => Promise<T>;
  onSealed: (sealed: T) => void;
  /** Set both to let the parent open the field; the + button then isn't shown. */
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  /** Stretch the field to its container, for a menu. */
  fill?: boolean;
}) {
  const [ownOpen, setOwnOpen] = useState(false);
  const open = controlledOpen ?? ownOpen;
  const setOpen = onOpenChange ?? setOwnOpen;
  const [key, setKey] = useState("");
  const { busy, error, run } = useAction();
  const close = () => {
    setOpen(false);
    setKey("");
  };
  if (!open) {
    if (controlledOpen !== undefined) return null;
    return (
      <button
        type="button"
        onClick={() => setOpen(true)}
        aria-label={`Add ${what}`}
        title={`Add ${what}`}
        className="inline-flex h-11 w-11 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink"
      >
        <Plus className="h-5 w-5" />
      </button>
    );
  }
  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!key.trim() || busy) return;
    await run(`Failed to seal ${what}`, async () => {
      const entry = await seal(key.trim());
      close();
      onSealed(entry);
    });
  };
  const iconButton =
    "inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink disabled:opacity-45";
  return (
    <form onSubmit={(e) => void submit(e)} className={`flex flex-col items-end gap-1 max-sm:w-full ${fill ? "w-full" : ""}`} autoComplete="off">
      <div className={`flex items-center gap-1.5 max-sm:w-full ${fill ? "w-full" : ""}`}>
        <input
          type="password"
          value={key}
          onChange={(e) => setKey(e.target.value)}
          onKeyDown={(e) => {
            if (e.key === "Escape") close();
          }}
          aria-label={what}
          placeholder={what}
          autoComplete="new-password"
          autoFocus
          spellCheck={false}
          className={`ui-field border border-line-2 bg-bg px-2.5 font-mono text-ink placeholder-ink-3 max-sm:min-w-0 max-sm:flex-1 ${fill ? "min-w-0 flex-1" : "w-[220px]"}`}
        />
        <button type="submit" disabled={!key.trim() || busy} aria-label={`Seal ${what}`} title="Seal" className={iconButton}>
          {busy ? <LineSpinner /> : <Check className="h-5 w-5" />}
        </button>
        <button type="button" onClick={close} aria-label="Cancel" title="Cancel" className={iconButton}>
          <Close className="h-5 w-5" />
        </button>
      </div>
      {error && <span className="max-w-[300px] text-right text-ui-meta text-err">{error}</span>}
    </form>
  );
}

/** How a row is removed, or null when the console can't remove it. */
export function removalOf(
  e: AuthEntry,
): { kind: "" | "api_key" | "oauth" | "provider"; confirm: string } | null {
  if (e.kind === "provider") {
    return {
      kind: "provider",
      confirm: `Remove the provider ${e.name.replace(/^provider\//, "")}? Agents started with it lose access at once.`,
    };
  }
  if (e.kind === "api_key") {
    return {
      kind: "api_key",
      confirm: `Remove the sealed API key for ${e.name}${e.profile ? ` from ${e.profile}` : ""}? A login for it is kept.`,
    };
  }
  if (e.kind === "oauth" && e.health !== "missing" && !e.active && e.account) {
    return { kind: "oauth", confirm: `Remove ${e.name}'s sign-in to ${e.account}${e.profile ? ` from ${e.profile}` : ""}?` };
  }
  if (e.kind === "oauth" && e.health !== "missing") {
    return {
      kind: "oauth",
      confirm: `Log ${e.name} out${e.profile ? ` of ${e.profile}` : ""}? Boxes lose its login at once; log in again to restore it.`,
    };
  }
  return null;
}
