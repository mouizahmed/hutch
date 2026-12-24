import { useCallback, useEffect, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import {
  api,
  APIError,
  errText,
  rootRepo,
  type Environment,
  type EnvironmentRecipe,
  type EnvironmentRecipeFile,
  type RecipeSource,
} from "../lib/api";
import { isGitHubRepo, RECIPE_FILES } from "../lib/environments";
import { SkeletonLine } from "./Loading";
import { PixelSelect } from "./PixelSelect";

export const SETUP_SCRIPT = "on-create.sh";

/** The text as a file: one newline at its end. */
export const asFile = (text: string) => `${text.trimEnd()}\n`;

interface Saved {
  branch?: string | undefined;
  pull_request?: string | undefined;
  note?: string | undefined;
}

/** The environment's recipe files, stored in Hutch or in the repository's
 * .hutch/, and an editor that saves them there. */
export function RecipeCard({
  environment,
  onBuild,
  onChanged,
}: {
  environment: Environment;
  /** Builds and snapshots the template; from a branch when the recipe is on one. */
  onBuild: (branch: string) => void;
  onChanged: () => Promise<void>;
}) {
  const id = environment.id;
  const [recipe, setRecipe] = useState<EnvironmentRecipe | null>(null);
  const [tab, setTab] = useState<string>(SETUP_SCRIPT);
  const [file, setFile] = useState<EnvironmentRecipeFile | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [draft, setDraft] = useState<string | null>(null);
  // The version the draft was started from: file can be refreshed under it.
  const [base, setBase] = useState<EnvironmentRecipeFile | null>(null);
  const [how, setHow] = useState<"pr" | "direct">("pr");
  const [busy, setBusy] = useState(false);
  const [stale, setStale] = useState(false);
  const [saved, setSaved] = useState<Saved | null>(null);

  const source = recipe?.source ?? environment.recipe_source;
  const root = rootRepo(environment);

  const loadRecipe = useCallback(
    () => api.getEnvironmentRecipe(id).then(setRecipe, (e: unknown) => setError(errText(e))),
    [id],
  );
  useEffect(() => {
    void loadRecipe();
  }, [loadRecipe]);

  const [seq, setSeq] = useState(0);
  useEffect(() => {
    let live = true;
    api.getEnvironmentRecipeFile(id, tab).then(
      (f) => live && setFile(f),
      (e: unknown) => live && setError(errText(e)),
    );
    return () => {
      live = false;
    };
  }, [id, tab, seq]);

  const movable = source === "hutch" && isGitHubRepo(root) && !!environment.github && !environment.isolated;

  const reload = () => {
    setStale(false);
    setError(null);
    setFile(null);
    setSeq((n) => n + 1);
    void loadRecipe();
  };

  const act = async (fn: () => Promise<void>) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(errText(e));
      setStale(e instanceof APIError && e.status === 409);
    } finally {
      setBusy(false);
    }
  };

  const save = () =>
    act(async () => {
      if (!base || draft === null) return;
      const res = await api.saveEnvironmentRecipeFile(id, {
        path: base.path,
        text: asFile(draft),
        sha: base.sha || undefined,
        branch: base.branch,
        direct: source === "repo" ? how === "direct" : undefined,
      });
      setSaved(res);
      setDraft(null);
      reload();
      await onChanged();
    });

  const remove = () => {
    if (!window.confirm(`Delete ${tab} from this environment's recipe?`)) return;
    void act(async () => {
      await api.deleteEnvironmentRecipeFile(id, tab);
      setSaved(null);
      reload();
      await onChanged();
    });
  };

  const promote = () => {
    if (!window.confirm("Move this recipe into the repository's .hutch/ with a pull request?")) return;
    void act(async () => {
      const res = await api.promoteEnvironmentRecipe(id, {});
      setSaved(res);
      reload();
      await onChanged();
    });
  };

  const keepIn = (recipe_source: RecipeSource) =>
    act(async () => {
      await api.updateEnvironment(id, { recipe_source });
      setSaved(null);
      reload();
      await onChanged();
    });

  const keepInHutch = () => {
    const copied = recipe?.files.length
      ? `Copies ${recipe.files.join(", ")} from the repository. Anything else in .hutch/ isn't copied.`
      : "No recipe files were found in the repository to copy.";
    if (window.confirm(`Keep this recipe in Hutch? ${copied} Builds stop using the repository's .hutch/.`)) void keepIn("hutch");
  };

  const unchanged = draft === null || !draft.trim() || asFile(draft) === base?.text;
  const current = file?.path === tab ? file : null;

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div>
          <h2 className="text-ui-section font-medium text-ink">Recipe</h2>
          <p className="mt-0.5 text-ui-meta text-ink-3">
            {source === "hutch" ? "Kept in Hutch." : `The repository's .hutch/${current?.branch ? ` on ${current.branch}` : ""}.`}
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {movable && !!recipe?.files.length && draft === null && (
            <button type="button" disabled={busy} onClick={promote} className="ui-button-secondary px-3.5">
              Move to repository
            </button>
          )}
          {source === "repo" && recipe && draft === null && (
            <button type="button" disabled={busy} onClick={keepInHutch} className="ui-button-secondary px-3.5">
              Keep in Hutch
            </button>
          )}
          {source === "hutch" && !!current?.sha && draft === null && (
            <button type="button" disabled={busy} onClick={remove} className="ui-button-secondary px-3.5">
              Delete file
            </button>
          )}
          {current?.can_push && draft === null && (
            <button
              type="button"
              onClick={() => {
                setSaved(null);
                setBase(current);
                setDraft(current.text);
              }}
              className="ui-button-secondary px-3.5"
            >
              {current.sha ? "Edit" : "Add"}
            </button>
          )}
        </div>
      </div>

      <div className="space-y-3 p-5">
        {source === "hutch" && recipe?.repo_has_recipe && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-warn px-4 py-3 text-ui-body text-ink">
            <span>The repository has a .hutch/ too, which isn&apos;t used.</span>
            <button type="button" disabled={busy} onClick={() => void keepIn("repo")} className="ui-button-secondary px-3.5">
              Use it
            </button>
          </div>
        )}
        {source === "repo" && recipe?.files.length === 0 && isGitHubRepo(root) && !environment.isolated && !saved && (
          <p className="text-ui-body text-ink-2">
            The branch this builds from has no recipe in .hutch/, so builds use Hutch&apos;s defaults. If you moved it there with a pull request, merge that first.
          </p>
        )}
        <Tabs
          selectedKey={tab}
          isDisabled={draft !== null}
          onSelectionChange={(k) => {
            setTab(String(k));
            setError(null);
            setStale(false);
            setFile(null);
          }}
        >
          <TabList aria-label="Recipe files" className="flex gap-1 overflow-x-auto">
            {RECIPE_FILES.map((name) => (
              <Tab
                key={name}
                id={name}
                className="inline-flex h-11 shrink-0 cursor-pointer items-center gap-1.5 rounded-[2px] px-3 font-mono text-ui-meta text-ink-2 outline-none data-focus-visible:bg-surface-2 data-hovered:text-ink data-selected:bg-accent-bg data-selected:text-ink"
              >
                {name}
                {recipe?.files.includes(name) && <span aria-label="present" className="h-1.5 w-1.5 rounded-full bg-ok-dot" />}
              </Tab>
            ))}
          </TabList>
        </Tabs>
        {saved && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-ui-body text-ok">
            <span className="min-w-0 break-words">
              {saved.pull_request ? (
                <>
                  Opened{" "}
                  <a href={saved.pull_request} target="_blank" rel="noreferrer" className="underline underline-offset-4">
                    {saved.pull_request.replace("https://github.com/", "")}
                  </a>
                  . Builds use it once it&apos;s merged. To try it before then, rebuild from its branch.
                </>
              ) : (
                (saved.note ?? (saved.branch ? `Committed to ${saved.branch}.` : "Saved."))
              )}
            </span>
            <button
              type="button"
              onClick={() => {
                setSaved(null);
                onBuild(saved.branch ?? "");
              }}
              className="ui-button-secondary px-3.5"
            >
              {saved.pull_request ? "Rebuild from its branch" : "Rebuild template"}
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
                  reload();
                }}
                className="ui-button-secondary px-3.5"
              >
                Discard my edit and reload
              </button>
            )}
          </div>
        )}
        {draft !== null ? (
          <>
            <textarea
              rows={Math.min(18, Math.max(6, draft.split("\n").length + 1))}
              autoFocus
              spellCheck={false}
              aria-label={base?.path ?? tab}
              value={draft}
              onChange={(e) => setDraft(e.target.value)}
              className="ui-textarea block w-full"
            />
            <div className="flex flex-wrap items-center justify-end gap-2">
              {source === "repo" && (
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
              )}
              <button
                type="button"
                disabled={busy}
                onClick={() => {
                  setDraft(null);
                  setError(null);
                }}
                className="ui-button-secondary px-4"
              >
                Cancel
              </button>
              <button type="button" disabled={busy || unchanged} onClick={() => void save()} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
                {busy ? "Saving..." : "Save"}
              </button>
            </div>
          </>
        ) : current ? (
          <>
            {current.sha ? (
              <pre className="max-h-[320px] overflow-auto rounded-[2px] bg-bg p-4 font-mono text-ui-meta text-ink">{current.text}</pre>
            ) : (
              <p className="text-ui-body text-ink-3">No {tab} yet.</p>
            )}
            {!current.can_push && (
              <p className="text-ui-meta text-ink-3">
                Read-only{current.account ? `: the GitHub account ${current.account} can't push here` : ""}.
              </p>
            )}
          </>
        ) : (
          !error && (
            <div role="status" aria-label="Loading recipe file" className="space-y-2.5">
              <SkeletonLine width="45%" className="h-[11px]" />
              <SkeletonLine width="60%" className="h-[11px]" />
            </div>
          )
        )}
      </div>
    </div>
  );
}
