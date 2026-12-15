import { useState } from "react";
import { ModalFrame } from "./Modals";
import { PixelSelect } from "./PixelSelect";
import { api, type AuthEntry } from "../lib/api";
import { useAction } from "../lib/hooks";

const field =
  "h-11 w-full rounded-[2px] border border-line-2 bg-bg px-3.5 font-mono text-[13px] text-ink placeholder-ink-3";
const label = "mb-1.5 block text-[11.5px] font-medium text-ink-2";

export interface ProviderPreset {
  name: string;
  protocol: "anthropic" | "openai";
  baseURL: string;
  header?: string | undefined;
}

/**
 * Seals an agent's API key, or a custom provider with its key, on hutchd. Boxes
 * only ever get a placeholder; the proxy swaps the real key in on the way out.
 */
export function SealAuthModal({
  mode,
  agents,
  initialAgent,
  initialProfile,
  initialProvider,
  onClose,
  onSealed,
}: {
  mode: "api_key" | "provider";
  agents: string[];
  initialAgent?: string | undefined;
  initialProfile?: string | undefined;
  initialProvider?: ProviderPreset | undefined;
  onClose: () => void;
  onSealed: (entry: AuthEntry) => void;
}) {
  const [agent, setAgent] = useState(initialAgent ?? agents[0] ?? "claude");
  const [profile, setProfile] = useState(initialProfile ?? "");
  const [name, setName] = useState(initialProvider?.name ?? "");
  const [protocol, setProtocol] = useState<"anthropic" | "openai">(initialProvider?.protocol ?? "openai");
  const [baseURL, setBaseURL] = useState(initialProvider?.baseURL ?? "");
  const [header, setHeader] = useState(initialProvider?.header ?? "");
  const [key, setKey] = useState("");
  const { busy: submitting, error, run } = useAction();
  const focusKey = Boolean(initialAgent || initialProvider);

  const provider = mode === "provider";
  const target = provider
    ? name.trim()
    : profile.trim()
      ? `${agent}:${profile.trim()}`
      : agent;
  const ready =
    !!target &&
    key.trim().length > 0 &&
    (!provider || baseURL.trim().length > 0);

  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!ready || submitting) return;
    await run("Failed to seal the key", async () => {
      const entry = await api.sealAuth(
        provider
          ? {
              name: target,
              kind: "provider",
              api_key: key.trim(),
              base_url: baseURL.trim(),
              protocol,
              header: header.trim() || undefined,
            }
          : { name: target, kind: "api_key", api_key: key.trim() },
      );
      setKey("");
      onSealed(entry);
    });
  };

  return (
    <ModalFrame
      title={provider ? "Add a custom provider" : "Add an API key"}
      footerHint={provider ? "hutch auth provider add" : "hutch auth set"}
      onClose={onClose}
    >
      <form onSubmit={(e) => void submit(e)} className="space-y-4" autoComplete="off">
        <p className="text-[12.5px] text-ink-2">
          {provider
            ? "An OpenAI- or Anthropic-compatible endpoint, such as OpenRouter or a LiteLLM gateway. Start an agent on it with --provider."
            : "Used instead of a login for this agent. A profile keeps it apart from the default, for a second account."}{" "}
          The key is sealed on hutchd and never shown again; boxes get a
          placeholder, and the proxy swaps the real key in only for{" "}
          {provider ? "the base URL's host" : "the agent's own hosts"}.
        </p>
        {provider ? (
          <>
            <div>
              <label className={label} htmlFor="auth-name">
                Name
              </label>
              <input
                id="auth-name"
                value={name}
                onChange={(e) => setName(e.target.value)}
                placeholder="openrouter"
                className={field}
                autoFocus={!focusKey}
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
                  placeholder="https://openrouter.ai/api/v1"
                  className={field}
                  inputMode="url"
                />
              </div>
            </div>
          </>
        ) : (
          <div className="grid gap-4 sm:grid-cols-2">
            <div>
              <label className={label}>Agent</label>
              <PixelSelect
                value={agent}
                onChange={setAgent}
                ariaLabel="Agent"
                options={agents.map((a) => ({ value: a, label: a }))}
              />
            </div>
            <div>
              <label className={label} htmlFor="auth-profile">
                Profile (optional)
              </label>
              <input
                id="auth-profile"
                value={profile}
                onChange={(e) => setProfile(e.target.value)}
                placeholder="default"
                className={field}
              />
            </div>
          </div>
        )}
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
            autoFocus={focusKey}
            spellCheck={false}
          />
        </div>
        {provider && (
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
        )}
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
            {submitting ? "Sealing..." : provider ? "Add provider" : "Seal key"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

/** How a row is removed, or null when the console can't remove it. */
export function removalOf(
  e: AuthEntry,
): { kind: "" | "api_key" | "provider"; confirm: string } | null {
  if (e.kind === "provider") {
    return {
      kind: "provider",
      confirm: `Remove the provider ${e.name.replace(/^provider\//, "")}? Agents started with it lose access at once.`,
    };
  }
  if (e.kind === "api_key") {
    return {
      kind: "api_key",
      confirm: `Remove the sealed API key for ${e.name}? A login captured for it is kept.`,
    };
  }
  if (e.kind === "oauth" && e.health !== "missing") {
    return {
      kind: "",
      confirm: `Log ${e.name} out? Boxes lose its login at once; log in again to restore it.`,
    };
  }
  return null;
}
