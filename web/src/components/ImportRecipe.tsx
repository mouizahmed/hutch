import { useEffect, useMemo, useState } from "react";
import { api, errText, rootRepo, type Environment, type RecipeImport, type RecipeImportSource } from "../lib/api";
import { isGitHubRepo, normalizeRepo } from "../lib/environments";
import { ModalFrame } from "./Modals";
import { RefPicker } from "./RefPicker";
import { RepoInput, useGitHubRepos } from "./RepoPicker";

type Found = { from: RecipeImportSource; files: RecipeImport["files"]; error: string };

/** Picks recipe files to copy, from a GitHub repository's .hutch/ or the template box. */
export function ImportRecipeModal({
  environment,
  fromBox,
  onClose,
  onImport,
}: {
  environment: Environment;
  fromBox: boolean;
  onClose: () => void;
  onImport: (from: RecipeImportSource, paths: string[]) => void;
}) {
  const github = useGitHubRepos();
  const [repo, setRepo] = useState(rootRepo(environment));
  const [ref, setRef] = useState("");
  const [found, setFound] = useState<Found | null>(null);
  const [picked, setPicked] = useState<string[]>([]);
  const id = normalizeRepo(repo);

  const from = useMemo<RecipeImportSource | null>(
    () => (fromBox ? { template_box: true } : isGitHubRepo(id) ? { repo: id, ref: ref || undefined } : null),
    [fromBox, id, ref],
  );
  useEffect(() => {
    if (!from) return;
    let live = true;
    // Once typing stops.
    const timer = setTimeout(() => {
      api.importRecipe(environment.id, from, { preview: true }).then(
        ({ files }) => {
          if (!live) return;
          setFound({ from, files, error: "" });
          // Your own files are replaced only when picked; the template box's are your recipe, changed.
          setPicked(files.filter((f) => f.status === "new" || (fromBox && f.status === "changed")).map((f) => f.path));
        },
        (e: unknown) => live && setFound({ from, files: [], error: errText(e) }),
      );
    }, 300);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [environment.id, from, fromBox]);

  const shown = found?.from === from ? found : null;
  const nothingNew = !!shown && !shown.error && shown.files.every((f) => f.status === "same");

  return (
    <ModalFrame title={fromBox ? "Save from template box" : "Import recipe"} onClose={onClose}>
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (from) onImport(from, picked);
        }}
        className="space-y-3"
      >
        {!fromBox && (
          <>
            <p className="text-ui-meta text-ink-3">Copies files from the .hutch/ folder of a repository. Nothing stays linked to it.</p>
            <div className="flex">
              {/* Again once the list is there, to show the repository already chosen. */}
              <RepoInput
                key={String(github.loading)}
                label="Repository"
                github={github}
                custom={!github.loading && !github.connected}
                value={repo}
                account={environment.github}
                onChange={(r) => {
                  setRepo(r);
                  setRef("");
                }}
              />
            </div>
            {isGitHubRepo(id) && <RefPicker key={id} ariaLabel="Branch" repo={id} account={environment.github} value={ref} onChange={setRef} />}
          </>
        )}
        {from && !shown && (
          <p role="status" className="text-ui-body text-ink-3">
            Looking for recipe files...
          </p>
        )}
        {shown?.error && (
          <p role="alert" className="text-ui-body text-err">
            {shown.error}
          </p>
        )}
        {nothingNew && <p className="text-ui-body text-ink-2">Everything there is in the recipe already.</p>}
        {shown && !shown.error && !nothingNew && (
          <div className="max-h-[260px] divide-y divide-line overflow-y-auto rounded-[2px] border border-line-2">
            {shown.files.map((f) => (
              <label key={f.path} className="flex items-center gap-2.5 px-3 py-2 font-mono text-ui-meta text-ink">
                <input
                  type="checkbox"
                  disabled={f.status === "same"}
                  checked={picked.includes(f.path)}
                  onChange={(e) => setPicked((all) => (e.target.checked ? [...all, f.path] : all.filter((p) => p !== f.path)))}
                />
                <span className="min-w-0 flex-1 truncate">{f.path}</span>
                <span className={f.status === "changed" ? "text-warn" : "text-ink-3"}>
                  {f.status === "changed" ? "replaces yours" : f.status === "same" ? "no change" : "new"}
                </span>
              </label>
            ))}
          </div>
        )}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={!shown || picked.length === 0} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
            {fromBox ? "Save" : "Import"} {picked.length === 1 ? "1 file" : `${picked.length} files`}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
