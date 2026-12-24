import { useCallback, useEffect, useState } from "react";
import { api, APIError, errText, type RecipeFile, type RecipeSaved } from "../lib/api";
import { SkeletonLine } from "./Loading";
import { PixelSelect } from "./PixelSelect";

export const SETUP_SCRIPT = "on-create.sh";

/** The text as a file: one newline at its end. */
export const asFile = (text: string) => `${text.trimEnd()}\n`;

// The last script read for each project, shown at once while GitHub is asked again.
const lastRead = new Map<string, RecipeFile>();

/** The project's .hutch/on-create.sh on GitHub, and an editor that commits it there. */
export function SetupScriptCard({
  projectId,
  onBuild,
}: {
  projectId: string;
  /** Builds and snapshots the template from a branch. */
  onBuild: (branch: string) => void;
}) {
  const onGitHub = projectId.startsWith("github.com/");
  const [file, setFile] = useState<RecipeFile | null>(() => lastRead.get(projectId) ?? null);
  const [error, setError] = useState<string | null>(null);
  const [draft, setDraft] = useState<string | null>(null);
  // The version the draft was started from: file can be refreshed under it.
  const [base, setBase] = useState<RecipeFile | null>(null);
  const [how, setHow] = useState<"pr" | "direct">("pr");
  const [saving, setSaving] = useState(false);
  const [stale, setStale] = useState(false);
  const [saved, setSaved] = useState<RecipeSaved | null>(null);

  const load = useCallback(async () => {
    setError(null);
    setStale(false);
    try {
      const f = await api.getRecipeFile(projectId, SETUP_SCRIPT);
      lastRead.set(projectId, f);
      setFile(f);
    } catch (e) {
      setError(errText(e));
    }
  }, [projectId]);

  useEffect(() => {
    if (onGitHub) void load();
  }, [load, onGitHub]);

  const save = async () => {
    if (!base || draft === null) return;
    setSaving(true);
    setError(null);
    try {
      const res = await api.saveRecipeFile({
        repo: projectId,
        path: SETUP_SCRIPT,
        text: asFile(draft),
        sha: base.sha,
        branch: base.branch,
        direct: how === "direct",
      });
      setSaved(res);
      setDraft(null);
      await load();
    } catch (e) {
      setError(errText(e));
      setStale(e instanceof APIError && e.status === 409);
    } finally {
      setSaving(false);
    }
  };

  const unchanged = draft === null || !draft.trim() || asFile(draft) === base?.text;

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div className="min-w-0">
          <h2 className="text-ui-section font-medium text-ink">Setup script</h2>
          <div className="mt-0.5 text-ui-meta text-ink-3">
            <span className="font-mono">.hutch/{SETUP_SCRIPT}</span>
            {file && ` on ${file.branch}`}. Runs in template builds and every new box.
          </div>
        </div>
        {file?.can_push && draft === null && (
          <button
            type="button"
            onClick={() => {
              setSaved(null);
              setBase(file);
              setDraft(file.text);
            }}
            className="ui-button-secondary px-3.5"
          >
            {file.sha ? "Edit" : "Add"}
          </button>
        )}
      </div>

      <div className="space-y-3 p-5">
        {saved && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-ui-body text-ok">
            <span className="min-w-0 break-words">
              {saved.pull_request ? (
                <>
                  Opened{" "}
                  <a href={saved.pull_request} target="_blank" rel="noreferrer" className="underline underline-offset-4">
                    {saved.pull_request.replace("https://github.com/", "")}
                  </a>
                  . New boxes run it once it&apos;s merged.
                </>
              ) : (
                (saved.note ?? `Committed to ${saved.branch}.`)
              )}
            </span>
            <button
              type="button"
              onClick={() => {
                setSaved(null);
                onBuild(saved.branch);
              }}
              className="ui-button-secondary px-3.5"
            >
              Rebuild template
            </button>
          </div>
        )}
        {error && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-ui-body text-err">
            <span className="min-w-0 break-words">{error}</span>
            {stale && (
              <button
                type="button"
                onClick={() => {
                  setDraft(null);
                  void load();
                }}
                className="ui-button-secondary px-3.5"
              >
                Discard my edit and reload
              </button>
            )}
          </div>
        )}
        {!onGitHub ? (
          <p className="text-ui-body text-ink-3">Only repositories on github.com can be read here. Edit the file in your checkout.</p>
        ) : draft !== null ? (
          <>
            <textarea
              rows={Math.min(18, Math.max(6, draft.split("\n").length + 1))}
              autoFocus
              spellCheck={false}
              aria-label="Setup script"
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              placeholder={"npm install --prefer-offline\nnpm run db:migrate"}
              className="ui-textarea block w-full"
            />
            <div className="flex flex-wrap items-center justify-end gap-2">
              <PixelSelect
                ariaLabel="How to save"
                mono={false}
                value={how}
                onChange={setHow}
                options={[
                  { value: "pr", label: "Open a pull request" },
                  { value: "direct", label: `Commit to ${base?.branch ?? "the branch"}` },
                ]}
                className="sm:mr-auto sm:max-w-[260px]"
              />
              <button type="button" disabled={saving} onClick={() => setDraft(null)} className="ui-button-secondary px-4">
                Cancel
              </button>
              <button
                type="button"
                disabled={saving || unchanged}
                onClick={() => void save()}
                className="ui-button-primary border border-cta px-4 disabled:opacity-45"
              >
                {saving ? "Saving..." : "Save"}
              </button>
            </div>
          </>
        ) : file ? (
          <>
            {file.sha ? (
              <pre className="max-h-[320px] overflow-auto rounded-[2px] bg-bg p-4 font-mono text-ui-meta text-ink">{file.text}</pre>
            ) : (
              <p className="text-ui-body text-ink-3">
                None yet, so nothing installs the project&apos;s dependencies unless its Dockerfile does.
              </p>
            )}
            {!file.can_push && (
              <p className="text-ui-meta text-ink-3">Read-only: the GitHub account {file.account} can&apos;t push here.</p>
            )}
          </>
        ) : (
          !error && (
            <div role="status" aria-label="Loading setup script" className="space-y-2.5">
              <SkeletonLine width="45%" className="h-[11px]" />
              <SkeletonLine width="60%" className="h-[11px]" />
            </div>
          )
        )}
      </div>
    </div>
  );
}
