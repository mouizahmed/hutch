import { useState } from "react";
import { api, errText, type Environment, type EnvironmentRepo } from "../lib/api";
import { cleanPath, normalizeRepo, repoName, reposProblem, shortRepo, workspacePath } from "../lib/environments";
import { RemoveButton } from "./Buttons";
import { ModalFrame } from "./Modals";
import { PixelPlus as Plus } from "./PixelIcons";
import { RefPicker } from "./RefPicker";
import { FolderInput, RepoInput, useGitHubRepos } from "./RepoPicker";

/** The environment's repositories, and where each is mounted. */
export function ReposCard({
  environment,
  onChanged,
  onNotify,
}: {
  environment: Environment;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const { repos } = environment;
  const [adding, setAdding] = useState(false);
  const [editing, setEditing] = useState<EnvironmentRepo | null>(null);

  const remove = async (r: EnvironmentRepo) => {
    if (!window.confirm(`Remove ${shortRepo(r.repo)} from ${environment.slug}?`)) return;
    try {
      await api.removeEnvironmentRepo(environment.id, r.path);
      onNotify(`Removed ${shortRepo(r.repo)}`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    }
  };

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">Repositories</h2>
        <button type="button" onClick={() => setAdding(true)} className="inline-flex ui-button-secondary items-center gap-1.5 bg-bg px-3.5">
          <Plus className="h-4 w-4" />
          Add repository
        </button>
      </div>
      {repos.length === 0 ? (
        <div className="px-5 py-4 text-ui-body text-ink-3">None. Boxes start with an empty /workspace.</div>
      ) : (
        <div className="divide-y-2 divide-bg">
          {repos.map((r) => (
            <div key={r.path} className="flex items-center gap-3 px-5 py-1.5">
              <div className="min-w-0 flex-1 py-1.5 font-mono">
                <a href={`https://${r.repo}`} target="_blank" rel="noreferrer" className="block truncate text-ui-body text-ink hover:underline">
                  {shortRepo(r.repo)}
                </a>
                <button
                  type="button"
                  onClick={() => setEditing(r)}
                  title="Change folder"
                  className="block max-w-full truncate text-ui-meta text-ink-3 underline decoration-line-strong underline-offset-4 hover:text-ink"
                >
                  {workspacePath(r.path)}
                </button>
              </div>
              <button
                type="button"
                onClick={() => setEditing(r)}
                title="Change branch"
                className="h-11 max-w-[45%] truncate px-2 font-mono text-ui-meta text-ink-2 underline decoration-line-strong underline-offset-4 hover:text-ink"
              >
                {r.ref || "default branch"}
              </button>
              <RemoveButton label={`Remove ${shortRepo(r.repo)}`} onClick={() => void remove(r)} />
            </div>
          ))}
        </div>
      )}
      {adding && <AddRepoModal environment={environment} onClose={() => setAdding(false)} onChanged={onChanged} onNotify={onNotify} />}
      {editing && <EditRepoModal environment={environment} repo={editing} onClose={() => setEditing(null)} onChanged={onChanged} />}
    </div>
  );
}

function AddRepoModal({
  environment,
  onClose,
  onChanged,
  onNotify,
}: {
  environment: Environment;
  onClose: () => void;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const github = useGitHubRepos();
  const [custom, setCustom] = useState(false);
  const [repo, setRepo] = useState("");
  const [path, setPath] = useState<string | null>(null);
  const [ref, setRef] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const { repos } = environment;
  // The first repository goes at /workspace.
  const mount = path ?? (repos.length === 0 ? "" : repoName(repo));
  const problem = repo.trim() ? reposProblem([...repos, { repo, path: mount }]) : "";
  const useURL = custom || (!github.loading && !github.connected);

  const submit = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.addEnvironmentRepo(environment.id, {
        repo: repo.trim(),
        path: cleanPath(mount),
        ...(ref.trim() ? { ref: ref.trim() } : {}),
      });
      onNotify(`Added ${shortRepo(normalizeRepo(repo))}`);
      onClose();
      await onChanged();
    } catch (err) {
      setError(errText(err));
      setBusy(false);
    }
  };

  return (
    <ModalFrame title="Add repository" onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="space-y-3">
        <div className="flex">
          <RepoInput
            label="Repository"
            github={github}
            custom={useURL}
            exclude={repos}
            value={repo}
            onChange={(r) => {
              setRepo(r);
              setRef("");
            }}
          />
        </div>
        {github.connected && (
          <button type="button" onClick={() => setCustom((c) => !c)} className="text-ui-meta text-ink-2 underline underline-offset-4 hover:text-ink">
            {custom ? "Pick from GitHub" : "Use a URL"}
          </button>
        )}
        <label className="block">
          <span className="mb-1 block text-ui-meta text-ink-3">Folder</span>
          <FolderInput value={mount} onChange={setPath} />
        </label>
        <div>
          <span className="mb-1 block text-ui-meta text-ink-3">Branch</span>
          <RefPicker key={normalizeRepo(repo)} ariaLabel="Branch" repo={normalizeRepo(repo)} account={environment.github} value={ref} onChange={setRef} />
        </div>
        {(problem || error) && <p role="alert" className="text-ui-meta text-err">{problem || error}</p>}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={busy || !repo.trim() || !!problem} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
            {busy ? "Adding..." : "Add repository"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

function EditRepoModal({
  environment,
  repo,
  onClose,
  onChanged,
}: {
  environment: Environment;
  repo: EnvironmentRepo;
  onClose: () => void;
  onChanged: () => Promise<void>;
}) {
  const [path, setPath] = useState(repo.path === "." ? "" : repo.path);
  const [ref, setRef] = useState(repo.ref ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const next = environment.repos.map((r) => (r.path === repo.path ? { ...r, path: cleanPath(path), ref: ref.trim() || undefined } : r));
  const problem = reposProblem(next);

  const submit = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await api.setEnvironmentRepos(environment.id, next);
      onClose();
      await onChanged();
    } catch (err) {
      setError(errText(err));
      setBusy(false);
    }
  };

  return (
    <ModalFrame title={shortRepo(repo.repo)} onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="space-y-3">
        <label className="block">
          <span className="mb-1 block text-ui-meta text-ink-3">Folder</span>
          <FolderInput value={path} onChange={setPath} />
        </label>
        <div>
          <span className="mb-1 block text-ui-meta text-ink-3">Branch</span>
          <RefPicker ariaLabel="Branch" repo={repo.repo} account={environment.github} value={ref} onChange={setRef} />
        </div>
        {(problem || error) && <p role="alert" className="text-ui-meta text-err">{problem || error}</p>}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={busy || !!problem} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
            {busy ? "Saving..." : "Save"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
