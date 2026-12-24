import { useCallback, useEffect, useRef, useState } from "react";
import { Button, Menu, MenuItem, MenuTrigger, Popover, Tab, TabList, Tabs } from "react-aria-components";
import { api, APIError, errText, type Environment, type EnvironmentRecipeFile, type RecipeRevision } from "../lib/api";
import { RECIPE_FILES } from "../lib/environments";
import { IconButton, RemoveButton } from "./Buttons";
import { ImportRecipeModal } from "./ImportRecipe";
import { SkeletonLine } from "./Loading";
import { PixelChevronDown as ChevronDown, PixelPencil as Pencil, PixelPlus as Plus } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";

export const SETUP_SCRIPT = "on-create.sh";

/** The text as a file: one newline at its end. */
export const asFile = (text: string) => `${text.trimEnd()}\n`;

const panel = "h-[300px] rounded-[2px] border border-line-2 bg-bg px-3.5 py-2.5 font-mono text-ui-body";

/** The environment's recipe: its files at any revision, and an editor for the newest. */
export function RecipeCard({
  environment,
  hasTemplateBox,
  needsBuild,
  refreshSeq,
  open,
  onBuild,
  onChanged,
}: {
  environment: Environment;
  hasTemplateBox: boolean;
  /** There's no template yet, or it lacks a change. */
  needsBuild: boolean;
  refreshSeq: number;
  /** A file to show, asked for from elsewhere on the page; a new object each time. */
  open: { file: string } | null;
  /** Builds and snapshots the template. */
  onBuild: () => void;
  onChanged: () => Promise<void>;
}) {
  const id = environment.id;
  const [revisions, setRevisions] = useState<RecipeRevision[] | null>(null);
  // The older revision being looked at, 0 for the newest.
  const [viewing, setViewing] = useState(0);
  const [tab, setTab] = useState<string>(SETUP_SCRIPT);
  // The last file loaded and what it was asked for as: it stays up until the next one is here.
  const [loaded, setLoaded] = useState<{ key: string; file: EnvironmentRecipeFile } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [draft, setDraft] = useState<string | null>(null);
  // The version the draft was started from: the file can be refreshed under it.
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
  const key = `${viewing} ${seq} ${tab}`;
  useEffect(() => {
    let live = true;
    api.getEnvironmentRecipeFile(id, tab, viewing).then(
      (file) => live && setLoaded({ key, file }),
      (e: unknown) => live && setError(errText(e)),
    );
    return () => {
      live = false;
    };
  }, [id, tab, viewing, key, refreshSeq]);

  const newest = revisions?.[0];
  const shown = viewing ? revisions?.find((r) => r.revision === viewing) : newest;
  const files = shown?.files ?? [];
  const tabs = [...RECIPE_FILES, ...files.filter((f) => !(RECIPE_FILES as readonly string[]).includes(f))];

  const show = (revision: number, path = tab) => {
    setViewing(revision);
    setTab(path);
    setError(null);
    setStale(false);
    setSeq((n) => n + 1);
  };

  const card = useRef<HTMLDivElement>(null);
  const [opened, setOpened] = useState(open);
  if (open !== opened) {
    setOpened(open);
    // An edit under way stays.
    if (open && draft === null) show(0, open.file);
  }
  useEffect(() => {
    if (open) card.current?.scrollIntoView({ block: "start" });
  }, [open]);

  /** Runs a change of the recipe, then shows what it made. */
  const change = async (fn: () => Promise<unknown>, path = tab) => {
    setBusy(true);
    setError(null);
    try {
      await fn();
      await Promise.all([loadRevisions(), onChanged()]);
      setDraft(null);
      setSaved(true);
      show(0, path);
    } catch (e) {
      setError(errText(e));
      setStale(e instanceof APIError && e.status === 409);
    } finally {
      setBusy(false);
    }
  };

  const save = () => {
    if (!base || draft === null) return;
    const text = asFile(draft);
    void change(async () => {
      await api.saveEnvironmentRecipeFile(id, { path: base.path, text, sha: base.sha || undefined });
      setLoaded({ key: "", file: { ...base, text } });
    });
  };
  const remove = () => {
    if (window.confirm(`Delete ${tab} from this environment's recipe?`)) void change(() => api.deleteEnvironmentRecipeFile(id, tab), SETUP_SCRIPT);
  };

  const unchanged = draft === null || !draft.trim() || asFile(draft) === base?.text;
  // Only the file asked for can be edited; whether it's there is known before it loads.
  const current = loaded?.key === key ? loaded.file : null;
  const exists = revisions ? files.includes(tab) : null;
  const button = "ui-button-secondary px-3.5";
  const menuItem = "cursor-pointer px-3.5 py-2.5 text-ui-body text-ink outline-none select-none data-focused:bg-surface-2";

  return (
    <div ref={card} className="scroll-mt-18 rounded-[2px] bg-surface md:scroll-mt-6">
      <div className="ui-card-header">
        <div className="flex items-center gap-4">
          <h2 className="text-ui-section font-medium text-ink">Recipe</h2>
          {saved && draft === null && newest && (
            <p role="status" className="text-ui-meta text-ink-2">
              <span className="text-ok">Saved as r{newest.revision}.</span>
              {needsBuild && (
                <>
                  {" "}
                  <button
                    type="button"
                    onClick={() => {
                      setSaved(false);
                      onBuild();
                    }}
                    className="text-ink underline underline-offset-4"
                  >
                    Rebuild the template
                  </button>{" "}
                  to use it.
                </>
              )}
            </p>
          )}
        </div>
        <div className={`flex flex-wrap items-center gap-2 ${draft === null ? "" : "invisible"}`}>
          {viewing ? (
            <button type="button" disabled={busy} onClick={() => void change(() => api.restoreRecipe(id, viewing))} className={button}>
              Restore r{viewing}
            </button>
          ) : (
            <MenuTrigger>
              <Button className={`${button} group inline-flex cursor-pointer items-center gap-2`}>
                Import
                <ChevronDown className="h-4 w-4 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
              </Button>
              <Popover placement="bottom end" offset={4} className="border border-line-2 bg-bg text-ink shadow-lg outline-none">
                <Menu className="py-1.5 outline-none">
                  <MenuItem onAction={() => setImporting("github")} className={menuItem}>
                    From GitHub
                  </MenuItem>
                  {hasTemplateBox && (
                    <MenuItem onAction={() => setImporting("box")} className={menuItem}>
                      From the template box
                    </MenuItem>
                  )}
                </Menu>
              </Popover>
            </MenuTrigger>
          )}
          {newest && (
            <PixelSelect
              ariaLabel="Revision"
              value={String(viewing || newest.revision)}
              onChange={(v) => show(Number(v) === newest.revision ? 0 : Number(v))}
              options={revisions.map((r) => ({
                value: String(r.revision),
                label: `r${r.revision} · ${new Date(r.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}`,
                desc: r.note,
              }))}
              className="w-[220px]!"
            />
          )}
        </div>
      </div>

      <div className="flex min-h-[60px] items-center justify-between gap-3 border-b-2 border-bg px-5 py-2">
        <Tabs selectedKey={tab} isDisabled={draft !== null} onSelectionChange={(k) => show(viewing, String(k))} className="min-w-0">
          <TabList aria-label="Recipe files" className="flex divide-x divide-line overflow-x-auto rounded-[2px] border border-line bg-bg">
            {tabs.map((name) => (
              <Tab
                key={name}
                id={name}
                className={`inline-flex h-9.5 shrink-0 cursor-pointer items-center px-3 font-mono text-ui-body outline-none transition-colors data-focus-visible:bg-surface-2 data-hovered:bg-surface-2 data-hovered:text-ink data-selected:bg-accent-bg data-selected:font-medium data-selected:text-ink ${
                  files.includes(name) ? "text-ink-2" : "text-ink-3"
                }`}
              >
                {name}
              </Tab>
            ))}
          </TabList>
        </Tabs>
        {draft !== null ? (
          <div className="flex shrink-0 items-center gap-2">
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
        ) : (
          !viewing &&
          exists !== null && (
            <div className="flex shrink-0 items-center">
              {exists && <RemoveButton label={`Delete ${tab}`} onClick={() => !busy && remove()} />}
              {!(exists && current?.binary) && (
                <IconButton
                  icon={exists ? <Pencil /> : <Plus />}
                  label={`${exists ? "Edit" : "Add"} ${tab}`}
                  onClick={() => {
                    if (!current || busy) return;
                    setSaved(false);
                    setBase(current);
                    setDraft(current.text);
                  }}
                />
              )}
            </div>
          )
        )}
      </div>

      <div className="space-y-3 p-5">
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
        {/* One height for every file, read or edited, so the page under it stays put. */}
        {draft !== null ? (
          <textarea
            autoFocus
            spellCheck={false}
            wrap="off"
            aria-label={base?.path ?? tab}
            value={draft}
            onChange={(e) => setDraft(e.target.value)}
            className="ui-textarea block h-[300px] w-full"
          />
        ) : exists && loaded?.file.sha && !loaded.file.binary ? (
          <pre className={`${panel} overflow-auto text-ink`}>{loaded.file.text}</pre>
        ) : (
          <div className={`${panel} text-ink-3`}>
            {exists === false ? (
              viewing ? `r${viewing} has no ${tab}.` : `No ${tab} yet.`
            ) : current?.binary ? (
              `${tab} isn't text.`
            ) : (
              !loaded &&
              !error && (
                <div role="status" aria-label="Loading recipe file" className="space-y-2.5">
                  <SkeletonLine width="45%" className="h-[11px]" />
                  <SkeletonLine width="60%" className="h-[11px]" />
                </div>
              )
            )}
          </div>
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
