import { useEffect, useState } from "react";
import { api, type CredentialProfile } from "../lib/api";
import { useAction } from "../lib/hooks";
import { PixelSelect } from "./PixelSelect";
import {
  PixelCheck as Check,
  PixelClose as Close,
  PixelPlus as Plus,
  PixelStar as Star,
  PixelStarFilled as StarFilled,
  PixelTrash as Trash2,
} from "./PixelIcons";

const iconButton =
  "inline-flex h-9 w-9 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink disabled:opacity-45";
const field =
  "h-9 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink placeholder-ink-3";

/**
 * ProfileBar is the Agents page's credential profile switcher: which profile's
 * logins, keys, providers and defaults the page below configures. It adds (+),
 * renames, deletes and stars (makes default) profiles, and sets the selected
 * one's Git name and email, which fall back to the global Git identity.
 */
export function ProfileBar({
  profiles,
  selected,
  globalGit,
  onSelect,
  onChanged,
  onNotify,
}: {
  profiles: CredentialProfile[];
  selected: string;
  /** The user layer's Git identity, which a profile without its own uses. */
  globalGit: { name: string; email: string };
  onSelect: (name: string) => void;
  /** The profiles changed: reload them, then select name when given. */
  onChanged: (select?: string) => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [mode, setMode] = useState<"view" | "new" | "rename">("view");
  const [name, setName] = useState("");
  const [copyFrom, setCopyFrom] = useState("");
  const { busy, error, setError, run } = useAction();
  const current = profiles.find((p) => p.name === selected);

  const reset = () => {
    setMode("view");
    setName("");
    setCopyFrom("");
    setError(null);
  };

  const submit = async (e: React.SubmitEvent) => {
    e.preventDefault();
    const n = name.trim();
    if (!n || busy) return;
    if (mode === "new") {
      await run("Failed to create the profile", async () => {
        await api.createProfile({ name: n, copy_from: copyFrom || undefined });
        onNotify(`Created profile ${n}`);
        reset();
        await onChanged(n);
      });
    } else {
      await run("Failed to rename the profile", async () => {
        await api.updateProfile(selected, { rename: n });
        onNotify(`Renamed ${selected} to ${n}`);
        reset();
        await onChanged(n);
      });
    }
  };

  const makeDefault = async () => {
    await run("Failed to set the default profile", async () => {
      await api.setDefaultProfile(selected);
      onNotify(`${selected} is the default profile`);
      await onChanged();
    });
  };

  const remove = async () => {
    if (!window.confirm(`Delete the profile ${selected} and every login, key and provider in it?`)) return;
    await run("Failed to delete the profile", async () => {
      await api.deleteProfile(selected);
      onNotify(`Deleted profile ${selected}`);
      await onChanged(profiles.find((p) => p.default)?.name);
    });
  };

  return (
    <div className="space-y-3 rounded-[2px] border border-line bg-surface px-5 py-3.5">
      {mode === "view" ? (
        <div className="flex flex-wrap items-center gap-2">
          <span className="mr-1 text-[12.5px] font-medium text-ink">Profile</span>
          <PixelSelect
            ariaLabel="Credential profile"
            value={selected}
            onChange={onSelect}
            options={profiles.map((p) => ({ value: p.name, label: p.default ? `${p.name} ★` : p.name }))}
            className="min-w-[180px]"
          />
          <button
            type="button"
            aria-pressed={current?.default ?? false}
            aria-label={current?.default ? "Default profile" : "Make default profile"}
            title={current?.default ? "Default profile" : "Make default profile"}
            disabled={busy || current?.default}
            onClick={() => void makeDefault()}
            className={`${iconButton} ${current?.default ? "cursor-default text-accent disabled:opacity-100" : ""}`}
          >
            {current?.default ? <StarFilled className="h-5 w-5" /> : <Star className="h-5 w-5" />}
          </button>
          <button
            type="button"
            onClick={() => {
              setMode("rename");
              setName(selected);
            }}
            className="inline-flex h-9 items-center rounded-[2px] border border-transparent px-2.5 text-[12.5px] text-ink-2 hover:border-line-2 hover:bg-surface-2 hover:text-ink"
          >
            Rename
          </button>
          <button
            type="button"
            aria-label="Delete profile"
            title={current?.default ? "The default profile can't be deleted" : "Delete profile"}
            disabled={busy || current?.default}
            onClick={() => void remove()}
            className={`${iconButton} hover:border-err-line hover:bg-err-bg hover:text-err`}
          >
            <Trash2 className="h-5 w-5" />
          </button>
          <button
            type="button"
            aria-label="New profile"
            title="New profile"
            onClick={() => setMode("new")}
            className={`${iconButton} ml-auto`}
          >
            <Plus className="h-5 w-5" />
          </button>
        </div>
      ) : (
        <form onSubmit={(e) => void submit(e)} className="flex flex-wrap items-center gap-2" autoComplete="off">
          <span className="mr-1 text-[12.5px] font-medium text-ink">{mode === "new" ? "New profile" : `Rename ${selected}`}</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape") reset();
            }}
            aria-label="Profile name"
            placeholder="work"
            autoFocus
            spellCheck={false}
            className={`${field} w-[180px]`}
          />
          {mode === "new" && (
            <PixelSelect
              ariaLabel="Copy from"
              value={copyFrom}
              onChange={setCopyFrom}
              options={[
                { value: "", label: "Start empty" },
                ...profiles.map((p) => ({ value: p.name, label: `Copy keys from ${p.name}` })),
              ]}
              className="min-w-[200px]"
            />
          )}
          <button type="submit" disabled={!name.trim() || busy} aria-label="Save" title="Save" className={iconButton}>
            <Check className="h-5 w-5" />
          </button>
          <button type="button" onClick={reset} aria-label="Cancel" title="Cancel" className={iconButton}>
            <Close className="h-5 w-5" />
          </button>
          {mode === "new" && copyFrom && (
            <span className="basis-full text-[11.5px] text-ink-3">
              Copies {copyFrom}&apos;s API keys, custom providers, default agent and models. Sign-ins aren&apos;t copied:
              sign in again in the new profile.
            </span>
          )}
        </form>
      )}
      {error && (
        <div className="rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2 text-[12.5px] text-err">{error}</div>
      )}
      {current && <ProfileGitIdentity key={current.name} profile={current} globalGit={globalGit} onNotify={onNotify} />}
    </div>
  );
}

/** A profile's Git author, each field falling back to the global identity. */
function ProfileGitIdentity({
  profile,
  globalGit,
  onNotify,
}: {
  profile: CredentialProfile;
  globalGit: { name: string; email: string };
  onNotify: (msg: string) => void;
}) {
  const [name, setName] = useState(profile.git_name ?? "");
  const [email, setEmail] = useState(profile.git_email ?? "");
  const [saved, setSaved] = useState({ name: profile.git_name ?? "", email: profile.git_email ?? "" });
  const { busy, error, run } = useAction();
  useEffect(() => {
    setName(profile.git_name ?? "");
    setEmail(profile.git_email ?? "");
    setSaved({ name: profile.git_name ?? "", email: profile.git_email ?? "" });
  }, [profile.git_name, profile.git_email]);
  const dirty = name.trim() !== saved.name || email.trim() !== saved.email;
  const fallback = (v: string) => (v ? `using global: ${v}` : "not set");
  const save = async (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!dirty || busy) return;
    await run("Failed to save the Git identity", async () => {
      const p = await api.updateProfile(profile.name, { git_name: name.trim(), git_email: email.trim() });
      setSaved({ name: p.git_name ?? "", email: p.git_email ?? "" });
      onNotify(`Saved ${profile.name}'s Git identity`);
    });
  };
  return (
    <form onSubmit={(e) => void save(e)} className="space-y-1.5" autoComplete="off">
      <div className="grid items-end gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]">
        <label className="block space-y-1 text-[11.5px] text-ink-3">
          <span>Git name</span>
          <input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={fallback(globalGit.name)}
            className={field}
            spellCheck={false}
          />
        </label>
        <label className="block space-y-1 text-[11.5px] text-ink-3">
          <span>Git email</span>
          <input
            value={email}
            onChange={(e) => setEmail(e.target.value)}
            placeholder={fallback(globalGit.email)}
            className={field}
            inputMode="email"
            spellCheck={false}
          />
        </label>
        <button
          type="submit"
          disabled={!dirty || busy}
          className="h-9 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
        >
          {busy ? "Saving..." : "Save"}
        </button>
      </div>
      {error && <div className="text-[12px] text-err">{error}</div>}
    </form>
  );
}
