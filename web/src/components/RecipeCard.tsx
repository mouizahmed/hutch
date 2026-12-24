import { useCallback, useEffect, useState } from "react";
import { Tab, TabList, Tabs } from "react-aria-components";
import { api, APIError, errText, type Environment, type EnvironmentRecipeFile, type RecipeRevision } from "../lib/api";
import { RECIPE_FILES } from "../lib/environments";
import { ImportRecipeModal } from "./ImportRecipe";
import { SkeletonLine } from "./Loading";
import { PixelSelect } from "./PixelSelect";

export const SETUP_SCRIPT = "on-create.sh";

/** The text as a file: one newline at its end. */
export const asFile = (text: string) => `${text.trimEnd()}\n`;

/** The environment's recipe: its files at any revision, and an editor for the newest. */
export function RecipeCard({
  environment,
  hasTemplateBox,
  refreshSeq,
  onBuild,
  onChanged,
}: {
  environment: Environment;
  hasTemplateBox: boolean;
  refreshSeq: number;
  /** Builds and snapshots the template. */
  onBuild: () => void;
  onChanged: () => Promise<void>;
}) {
  const id = environment.id;
  const [revisions, setRevisions] = useState<RecipeRevision[] | null>(null);
  // The older revision being looked at, 0 for the newest.
  const [viewing, setViewing] = useState(0);
  const [tab, setTab] = useState<string>(SETUP_SCRIPT);
  const [file, setFile] = useState<EnvironmentRecipeFile | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [draft, setDraft] = useState<string | null>(null);
  // The version the draft was started from: file can be refreshed under it.
  const [base, setBase] = useState<EnvironmentRecipeFile | null>(null);
  const [busy, setBusy] = useState(false);
  const [stale, setStale] = useState(false);
  const [saved, setSaved] = useState(false);
  const [importing, setImporting] = useState<"github" | "box" | null>(null);

  const loadRevisions = useCallback(() => api.listRecipeRevisions(id).then(setRevisions, (e: unknown) => setError(errText(e))), [id]);
  useEffect(() => {
    void loadRevisions();
  }, [loadRevisions, refreshSeq]);

  const [seq, setSeq] = useState(0);
  useEffect(() => {
    let live = true;
    api.getEnvironmentRecipeFile(id, tab, viewing).then(
      (f) => live && setFile(f),
      (e: unknown) => live && setError(errText(e)),
    );
    return () => {
      live = false;
    };
  }, [id, tab, viewing, seq, refreshSeq]);

  const newest = revisions?.[0];
  const shown = viewing ? revisions?.find((r) => r.revision === viewing) : newest;
  const files = shown?.files ?? [];
  const tabs = [...RECIPE_FILES, ...files.filter((f) => !(RECIPE_FILES as readonly string[]).includes(f))];

  const show = (revision: number, path = tab) => {
    setViewing(revision);
    setTab(path);
    setError(null);
    setStale(false);
    setFile(null);
    setSeq((n) => n + 1);
  };

  /** Runs a change of the recipe, then shows what it made. */
  const change = async (fn: () => Promise<unknown>, path = tab) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      setDraft(null);
      setSaved(true);
      show(0, path);
      await loadRevisions();
      await onChanged();
    } catch (e) {
      setError(errText(e));
      setStale(e instanceof APIError && e.status === 409);
    } finally {
      setBusy(false);
    }
  };

  const save = () => {
    if (!base || draft === null) return;
    void change(() => api.saveEnvironmentRecipeFile(id, { path: base.path, text: asFile(draft), sha: base.sha || undefined }));
  };
  const remove = () => {
    if (window.confirm(`Delete ${tab} from this environment's recipe?`)) void change(() => api.deleteEnvironmentRecipeFile(id, tab), SETUP_SCRIPT);
  };

  const unchanged = draft === null || !draft.trim() || asFile(draft) === base?.text;
  const current = file?.path === tab ? file : null;
  const button = "ui-button-secondary px-3.5";

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">Recipe</h2>
        {draft === null && (
          <div className="flex flex-wrap items-center gap-2">
            {newest && (
              <PixelSelect
                ariaLabel="Revision"
                value={String(viewing || newest.revision)}
                onChange={(v) => show(Number(v) === newest.revision ? 0 : Number(v))}
                options={revisions.map((r) => ({
                  value: String(r.revision),
                  label: `r${r.revision}`,
                  desc: `${r.note}, ${new Date(r.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}`,
                }))}
                className="w-[260px]!"
              />
            )}
            {viewing ? (
              <button type="button" disabled={busy} onClick={() => void change(() => api.restoreRecipe(id, viewing))} className={button}>
                Restore r{viewing}
              </button>
            ) : (
              <>
                {hasTemplateBox && (
                  <button type="button" onClick={() => setImporting("box")} className={button}>
                    Save from template box
                  </button>
                )}
                <button type="button" onClick={() => setImporting("github")} className={button}>
                  Import
                </button>
                {!!current?.sha && (
                  <button type="button" disabled={busy} onClick={remove} className={button}>
                    Delete file
                  </button>
                )}
                {current && !current.binary && (
                  <button
                    type="button"
                    onClick={() => {
                      setSaved(false);
                      setBase(current);
                      setDraft(current.text);
                    }}
                    className={button}
                  >
                    {current.sha ? "Edit" : "Add"}
                  </button>
                )}
              </>
            )}
          </div>
        )}
      </div>

      <div className="space-y-3 p-5">
        <Tabs selectedKey={tab} isDisabled={draft !== null} onSelectionChange={(k) => show(viewing, String(k))}>
          <TabList aria-label="Recipe files" className="flex gap-1 overflow-x-auto">
            {tabs.map((name) => (
              <Tab
                key={name}
                id={name}
                className="inline-flex h-11 shrink-0 cursor-pointer items-center gap-1.5 rounded-[2px] px-3 font-mono text-ui-meta text-ink-2 outline-none data-focus-visible:bg-surface-2 data-hovered:text-ink data-selected:bg-accent-bg data-selected:text-ink"
              >
                {name}
                {files.includes(name) && <span aria-label="present" className="h-1.5 w-1.5 rounded-full bg-ok-dot" />}
              </Tab>
            ))}
          </TabList>
        </Tabs>
        {saved && newest && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-[2px] border border-ok-line bg-ok-bg px-4 py-3 text-ui-body text-ok">
            <span>Saved as r{newest.revision}. New boxes have it once the template is rebuilt.</span>
            <button
              type="button"
              onClick={() => {
                setSaved(false);
                onBuild();
              }}
              className={button}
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
                  show(0);
                  void loadRevisions();
                }}
                className={button}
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
              <button type="button" disabled={busy || unchanged} onClick={save} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
                {busy ? "Saving..." : "Save"}
              </button>
            </div>
          </>
        ) : current?.binary ? (
          <p className="text-ui-body text-ink-3">{tab} isn&apos;t text.</p>
        ) : current?.sha ? (
          <pre className="max-h-[320px] overflow-auto rounded-[2px] bg-bg p-4 font-mono text-ui-meta text-ink">{current.text}</pre>
        ) : current ? (
          <p className="text-ui-body text-ink-3">{viewing ? `r${viewing} has no ${tab}.` : `No ${tab} yet.`}</p>
        ) : (
          !error && (
            <div role="status" aria-label="Loading recipe file" className="space-y-2.5">
              <SkeletonLine width="45%" className="h-[11px]" />
              <SkeletonLine width="60%" className="h-[11px]" />
            </div>
          )
        )}
      </div>
      {importing && (
        <ImportRecipeModal
          environment={environment}
          fromBox={importing === "box"}
          onClose={() => setImporting(null)}
          onImport={(from, paths) => {
            setImporting(null);
            void change(() => api.importRecipe(id, from, { paths }), paths.includes(tab) ? tab : paths[0]);
          }}
        />
      )}
    </div>
  );
}
