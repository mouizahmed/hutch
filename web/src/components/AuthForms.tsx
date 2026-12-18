import { useState } from "react";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { api, type AuthEntry, type ProviderPreset } from "../lib/api";
import { useAction } from "../lib/hooks";
import { PixelCheck as Check, PixelClose as Close, PixelPlus as Plus } from "./PixelIcons";

const field =
  "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
const label = "mb-1.5 block text-[11.5px] font-medium text-ink-2";

/**
 * Adds a custom provider with its key, in a credential profile, on hutchd.
 * Boxes only ever get a placeholder; the proxy swaps the real key in on the way
 * out. Known keys (an agent's, a preset provider's, GitHub's) are typed inline
 * on their row instead (InlineKeyInput), since their target is fixed.
 */
export function SealAuthModal({
  profile,
  presets,
  onClose,
  onSealed,
}: {
  profile: string;
  presets: ProviderPreset[];
  onClose: () => void;
  onSealed: (entry: AuthEntry) => void;
}) {
  const [presetName, setPresetName] = useState("");
  const [name, setName] = useState("");
  const [protocol, setProtocol] = useState<"anthropic" | "openai">("openai");
  const [baseURL, setBaseURL] = useState("");
  const [header, setHeader] = useState("");
  const [key, setKey] = useState("");
  const { busy: submitting, error, run } = useAction();
  const preset = presets.find((p) => p.name === presetName);
  const selectPreset = (value: string) => {
    const selected = presets.find((p) => p.name === value);
    setPresetName(value);
    setName(selected?.name ?? "");
    setProtocol(selected?.protocol ?? "openai");
    setBaseURL(selected?.base_url ?? "");
    setHeader(selected?.header ?? "");
  };

  const target = name.trim();
  const ready = !!target && key.trim().length > 0 && baseURL.trim().length > 0;

  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!ready || submitting) return;
    await run("Failed to seal the key", async () => {
      const entry = await api.sealAuth({
        name: target,
        profile,
        kind: "provider",
        api_key: key.trim(),
        base_url: baseURL.trim(),
        protocol,
        header: header.trim() || undefined,
      });
      setKey("");
      onSealed(entry);
    });
  };

  return (
    <ModalFrame
      title={`Add a custom provider to ${profile}`}
      footerHint={`hutch auth provider add --profile ${profile}`}
      onClose={onClose}
    >
      <form onSubmit={(e) => void submit(e)} className="space-y-4" autoComplete="off">
        <p className="text-[12.5px] text-ink-2">
          An OpenAI- or Anthropic-compatible endpoint, such as OpenRouter or a
          LiteLLM gateway. Start an agent on it with --provider. The key is
          sealed on hutchd and never shown again; boxes get a placeholder, and
          the proxy swaps the real key in only for the base URL&apos;s host.
        </p>
        {presets.length > 0 && (
          <div>
            <span className={label}>Provider preset</span>
            <PixelSelect
              value={presetName}
              onChange={selectPreset}
              ariaLabel="Provider preset"
              options={[
                { value: "", label: "Custom endpoint" },
                ...presets.map((p) => ({ value: p.name, label: `${p.label} (${p.protocol})` })),
              ]}
            />
          </div>
        )}
        <div>
          <label className={label} htmlFor="auth-name">
            Name
          </label>
          <input
            id="auth-name"
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="my-gateway"
            className={field}
            autoFocus
          />
        </div>
        <div className="grid gap-4 sm:grid-cols-[160px_minmax(0,1fr)]">
          <div>
            <label className={label}>Protocol</label>
            <PixelSelect
              value={protocol}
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
              placeholder="https://gateway.example.com/v1"
              className={field}
              inputMode="url"
            />
          </div>
        </div>
        <div>
          <label className={label} htmlFor="auth-key">
            API key
            {preset && (
              <a href={preset.key_url} target="_blank" rel="noreferrer" className="ml-2 text-accent hover:underline">
                Get a key
              </a>
            )}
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
        <div>
          <label className={label} htmlFor="auth-header">
            Extra auth header (optional)
          </label>
          <input
            id="auth-header"
            value={header}
            onChange={(e) => setHeader(e.target.value)}
            placeholder="X-Api-Key"
            className={field}
          />
        </div>
        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12.5px] text-err">
            {error}
          </div>
        )}
        <div className="flex justify-end gap-2">
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          <button
            type="submit"
            disabled={!ready || submitting}
            className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-45"
          >
            {submitting ? "Sealing..." : "Add provider"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

/**
 * InlineKeyInput is a row's "+": a password field with ✓ and ✕, for a key
 * whose target the row already fixes (an agent's key or key slot, a preset
 * provider, a GitHub token). seal sends it.
 */
export function InlineKeyInput<T = AuthEntry>({
  label: what,
  seal,
  onSealed,
}: {
  /** What the key is for, for the field's label. */
  label: string;
  seal: (key: string) => Promise<T>;
  onSealed: (sealed: T) => void;
}) {
  const [open, setOpen] = useState(false);
  const [key, setKey] = useState("");
  const { busy, error, run } = useAction();
  const close = () => {
    setOpen(false);
    setKey("");
  };
  if (!open) {
    return (
      <button
        type="button"
        onClick={() => setOpen(true)}
        aria-label={`Add ${what}`}
        title={`Add ${what}`}
        className="inline-flex h-8 w-8 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink"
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
    "inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink disabled:opacity-45";
  return (
    <form onSubmit={(e) => void submit(e)} className="flex flex-col items-end gap-1" autoComplete="off">
      <div className="flex items-center gap-1.5">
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
          className="h-8 w-[220px] rounded-[2px] border border-line-2 bg-bg px-2.5 font-mono text-[12px] text-ink placeholder-ink-3"
        />
        <button type="submit" disabled={!key.trim() || busy} aria-label={`Seal ${what}`} title="Seal" className={iconButton}>
          <Check className="h-5 w-5" />
        </button>
        <button type="button" onClick={close} aria-label="Cancel" title="Cancel" className={iconButton}>
          <Close className="h-5 w-5" />
        </button>
      </div>
      {error && <span className="max-w-[300px] text-right text-[11.5px] text-err">{error}</span>}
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
