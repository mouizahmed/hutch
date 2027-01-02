import { useEffect, useMemo, useState } from "react";
import { api, errText, rootRepo, type Environment, type RecipeImport, type RecipeImportSource } from "../lib/api";
import { isGitHubRepo, remoteRepo } from "../lib/environments";
import { SkeletonText } from "./Loading";
import { ModalFrame } from "./Modals";
import { RefPicker } from "./RefPicker";
import { AccountNote, RepoInput, useGitHubRepos } from "./RepoPicker";

type Found = { from: RecipeImportSource; files: RecipeImport["files"]; error: string };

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
  const id = remoteRepo(repo);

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
        className="ui-form"
      >
        {!fromBox && (
          <>
            <p className="text-ui-meta text-ink-3">Copies files from the .hutch/ folder of a repository. Nothing stays linked to it.</p>
            <AccountNote github={github} account={environment.github} from="environment" />
            <RepoInput
              label="Repository"
              github={github}
              value={repo}
              account={environment.github}
              onChange={(r) => {
                setRepo(r);
                setRef("");
              }}
            />
            {id && !isGitHubRepo(id) && <p className="text-ui-meta text-err">Recipes can only be imported from GitHub.</p>}
            {isGitHubRepo(id) && <RefPicker key={id} ariaLabel="Branch" repo={id} account={environment.github} value={ref} onChange={setRef} />}
          </>
        )}
        {from && !shown && (
          <SkeletonText lines={3} label="Looking for recipe files" className="-mx-5 border-y-2 border-bg px-5 py-3" />
        )}
        {shown?.error && (
          <p role="alert" className="text-ui-body text-err">
            {shown.error}
          </p>
        )}
        {nothingNew && <p className="text-ui-body text-ink-2">Everything there is in the recipe already.</p>}
        {shown && !shown.error && !nothingNew && (
          <div className="-mx-5 max-h-[260px] divide-y-2 divide-bg overflow-y-auto border-y-2 border-bg">
            {shown.files.map((f) => (
              <label key={f.path} className="flex items-center gap-2.5 px-5 py-2 font-mono text-ui-meta text-ink">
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
