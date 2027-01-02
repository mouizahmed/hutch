import { useState } from "react";
import { api, errText, type Environment, type EnvironmentRepo } from "../lib/api";
import { boxAccountNote, cleanPath, pickedFrom, remoteRepo, repoName, reposProblem, shortRepo, workspacePath } from "../lib/environments";
import { RemoveButton } from "./Buttons";
import { ModalFrame } from "./Modals";
import { PixelPlus as Plus } from "./PixelIcons";
import { RefPicker } from "./RefPicker";
import { AccountNote, AccountSelect, FolderInput, RepoInput, useGitHubRepos } from "./RepoPicker";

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
      {adding && (
        <AddRepoModal
          repos={repos}
          account={environment.github}
          from="environment"
          onClose={() => setAdding(false)}
          onAdd={async (r) => {
            await api.addEnvironmentRepo(environment.id, r);
            onNotify(`Added ${shortRepo(remoteRepo(r.repo))}`);
            setAdding(false);
            await onChanged();
          }}
        />
      )}
      {editing && <EditRepoModal environment={environment} repo={editing} onClose={() => setEditing(null)} onChanged={onChanged} />}
    </div>
  );
}

export function AddRepoModal({
  repos,
  account: given = "",
  from,
  onClose,
  onAdd,
  children,
}: {
  /** Those there already. */
  repos: EnvironmentRepo[];
  account: string | undefined;
  /** Where the account comes from; without it, it's chosen here, for a box that has given. */
  from?: "environment" | "box" | undefined;
  onClose: () => void;
  /** Adds it and closes the dialog; chosen says the folder was typed rather than proposed. */
  onAdd: (repo: EnvironmentRepo, chosen: boolean, account: string) => Promise<void>;
  children?: React.ReactNode;
}) {
  const github = useGitHubRepos();
  const [repo, setRepo] = useState("");
  const [path, setPath] = useState<string | null>(null);
  const [ref, setRef] = useState("");
  const [picked, setPicked] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const choosing = !from && github.accounts.length > 0;
  const account = (choosing ? picked : null) ?? given;
  const id = remoteRepo(repo);
  // The first repository goes at /workspace.
  const mount = path ?? (repos.length === 0 ? "" : repoName(id));
  const problem = id && reposProblem([...repos, { repo, path: mount }]);

  const submit = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    setBusy(true);
    setError(null);
    try {
      await onAdd({ repo: repo.trim(), path: cleanPath(mount), ...(ref.trim() ? { ref: ref.trim() } : {}) }, path !== null, account);
    } catch (err) {
      setError(errText(err));
      setBusy(false);
    }
  };

  return (
    <ModalFrame title="Add repository" onClose={onClose}>
      <form onSubmit={(e) => void submit(e)} className="ui-form">
        {choosing ? (
          <>
            <AccountSelect
              accounts={github.accounts}
              none
              value={account}
              onChange={(next) => {
                setPicked(next);
                if (next !== account && pickedFrom(repo, github.repos, account)) setRepo("");
                setRef("");
              }}
            />
            <p className="text-ui-meta text-ink-3">{boxAccountNote(account, given)}</p>
          </>
        ) : (
          <AccountNote github={github} account={account} from={from} />
        )}
        <RepoInput
          label="Repository"
          github={github}
          exclude={repos}
          account={account}
          value={repo}
          onChange={(r) => {
            setRepo(r);
            setRef("");
          }}
        />
        <label className="block">
          <span className="ui-label">Folder</span>
          <FolderInput value={mount} onChange={setPath} />
        </label>
        <div>
          <span className="ui-label">Branch</span>
          <RefPicker key={`${id} ${account}`} ariaLabel="Branch" repo={id} account={account} value={ref} onChange={setRef} />
        </div>
        {children}
        {(problem || error) && <p role="alert" className="text-ui-meta text-err">{problem || error}</p>}
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={busy || !id || !!problem} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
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
      <form onSubmit={(e) => void submit(e)} className="ui-form">
        <label className="block">
          <span className="ui-label">Folder</span>
          <FolderInput value={path} onChange={setPath} />
        </label>
        <div>
          <span className="ui-label">Branch</span>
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
