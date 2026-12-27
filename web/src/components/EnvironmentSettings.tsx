import { useEffect, useState, type ReactNode } from "react";
import { api, errText, type Environment, type EnvironmentGitHubAccount } from "../lib/api";
import { useAction, useProfiles } from "../lib/hooks";
import { PixelSelect } from "./PixelSelect";

function Row({ title, help, warning, children }: { title: string; help: string; warning?: string | undefined; children: ReactNode }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 px-5 py-3.5">
      <div className="min-w-0 flex-1 basis-60">
        <div className="text-ui-body font-medium text-ink">{title}</div>
        <p className="mt-0.5 text-ui-meta text-ink-3">{help}</p>
        {warning && <p className="mt-0.5 text-ui-meta text-warn">{warning}</p>}
      </div>
      {children}
    </div>
  );
}

/** A name typed over, saved with its own button; a refusal is shown under it. */
function TextRow({ title, help, value, onSave }: { title: string; help: string; value: string; onSave: (next: string) => Promise<void> }) {
  const [typed, setTyped] = useState<string | null>(null);
  const { busy, error, setError, run } = useAction();
  const next = typed ?? value;
  return (
    <Row title={title} help={help}>
      <form
        className="flex w-full max-w-[280px] gap-2"
        onSubmit={(e) => {
          e.preventDefault();
          void run(`Failed to change the ${title.toLowerCase()}`, async () => {
            await onSave(next);
            setTyped(null);
          });
        }}
      >
        <input
          type="text"
          aria-label={title}
          value={next}
          onChange={(e) => {
            setTyped(e.target.value);
            setError(null);
          }}
          autoCapitalize="off"
          spellCheck={false}
          className="ui-input min-w-0 flex-1"
        />
        <button type="submit" disabled={busy || next === value} className="ui-button-secondary px-4 disabled:opacity-45">
          Save
        </button>
      </form>
      {error && (
        <p role="alert" className="w-full text-ui-meta text-err">
          {error}
        </p>
      )}
    </Row>
  );
}

/** What the environment is called, and what its boxes run as: its GitHub account, credential profile and isolation. */
export function SettingsCard({
  environment,
  refreshSeq,
  onChanged,
  onRenamed,
  onNotify,
  onDelete,
}: {
  environment: Environment;
  refreshSeq: number;
  onChanged: () => Promise<void>;
  /** Its slug changed. */
  onRenamed: (from: string, to: string) => void;
  onNotify: (msg: string) => void;
  /** Asks first. */
  onDelete: () => void;
}) {
  const [accounts, setAccounts] = useState<EnvironmentGitHubAccount[] | null>(null);
  const [saving, setSaving] = useState(false);
  const profiles = useProfiles(refreshSeq);
  useEffect(() => {
    let live = true;
    api.environmentGitHubAccounts(environment.id).then(
      (res) => live && setAccounts(res.accounts),
      () => live && setAccounts([]),
    );
    return () => {
      live = false;
    };
  }, [environment.id, refreshSeq]);

  const save = async (change: Parameters<typeof api.updateEnvironment>[1], done: string) => {
    if (saving) return;
    setSaving(true);
    try {
      await api.updateEnvironment(environment.id, change);
      onNotify(done);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    } finally {
      setSaving(false);
    }
  };
  const setIsolated = (isolated: boolean) => {
    if (
      !isolated &&
      !window.confirm("Turn off isolation? Its boxes can then use your logins, GitHub access and synced config, with normal egress.")
    ) {
      return;
    }
    void save({ isolated }, `${environment.slug} is ${isolated ? "isolated" : "no longer isolated"}`);
  };

  const { slug, github = "", profile = "" } = environment;
  const access = accounts?.find((a) => a.login === github)?.access;

  const rename = async (change: { name: string } | { slug: string }) => {
    const res = await api.updateEnvironment(environment.id, change);
    onNotify(`Saved ${res.slug}`);
    if (res.slug !== slug) onRenamed(slug, res.slug);
    await onChanged();
  };

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">Settings</h2>
      </div>
      <div className="divide-y-2 divide-bg">
        <TextRow title="Name" help="What the console calls it." value={environment.name ?? slug} onSave={(name) => rename({ name })} />
        <TextRow title="Slug" help="Its short name in commands and box names. It can't change while the environment has boxes or snapshots." value={slug} onSave={(next) => rename({ slug: next })} />
        {!environment.isolated && (
          <Row
            title="GitHub account"
            help="Boxes clone, push and commit as this account."
            warning={
              !github
                ? "Without one, boxes can't push or clone private repositories."
                : access === "none"
                  ? `${github} can't see every repository here.`
                  : access === "read"
                    ? `${github} can't push to every repository here.`
                    : undefined
            }
          >
            <PixelSelect
              ariaLabel="GitHub account"
              value={github}
              onChange={(next) => {
                if (next !== github) void save({ github: next }, next ? `${slug} uses the GitHub account ${next}` : `${slug} has no GitHub account`);
              }}
              options={[
                { value: "", label: accounts?.length === 0 ? "None signed in" : "None" },
                // Until they load, the one it has.
                ...(accounts === null && github ? [{ value: github, label: github }] : []),
                ...(accounts ?? []).map((a) => ({
                  value: a.login,
                  label: `${a.login}${a.main ? " ★" : ""}`,
                  desc: a.access === "none" ? "Can't see every repository here" : a.access === "read" ? "Can't push to every repository here" : undefined,
                  disabled: a.access === "none" && a.login !== github,
                })),
              ]}
              className="max-w-[280px]"
            />
          </Row>
        )}
        {!environment.isolated && profiles.length > 1 && (
          <Row title="Credential profile" help="New boxes and builds take its logins. Existing boxes keep theirs.">
            <PixelSelect
              ariaLabel="Credential profile"
              value={profile}
              onChange={(next) => {
                if (next !== profile) void save({ profile: next }, next ? `${slug} takes the profile ${next}` : `${slug} takes the default profile`);
              }}
              options={[
                { value: "", label: `Default (${profiles.find((p) => p.default)?.name ?? "default"})` },
                ...profiles.map((p) => ({ value: p.name, label: p.name })),
              ]}
              className="max-w-[280px]"
            />
          </Row>
        )}
        <Row title="Isolated" help="For untrusted code: no logins, GitHub access or synced config, and no network by default.">
          <input
            type="checkbox"
            aria-label="Isolated"
            checked={!!environment.isolated}
            disabled={saving}
            onChange={(e) => setIsolated(e.target.checked)}
          />
        </Row>
        <Row title="Delete environment" help="With its templates, recipe, secrets and history. Its repositories aren't touched.">
          <button type="button" onClick={onDelete} className="ui-button border border-err-line bg-err-bg px-4 text-err hover:opacity-90">
            Delete...
          </button>
        </Row>
      </div>
    </div>
  );
}
