import { useCallback, useEffect, useState } from "react";
import { Button, ComboBox, ListBox, ListBoxItem, Popover } from "react-aria-components";
import { api, errText, type EnvironmentRepo, type GitHubRepo } from "../lib/api";
import { normalizeRepo } from "../lib/environments";
import { ComboInput } from "./ComboInput";
import {
  PixelCheck as Check,
  PixelChevronDown as ChevronDown,
  PixelLock as Lock,
  PixelRefresh as RefreshCw,
  PixelSearch as Search,
} from "./PixelIcons";

export function useGitHubRepos() {
  const [loading, setLoading] = useState(true);
  const [connected, setConnected] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [repos, setRepos] = useState<GitHubRepo[]>([]);
  const reload = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const res = await api.listGitHubRepos();
      setConnected(res.connected);
      setRepos(res.repos);
      if (res.error) setError(res.error);
    } catch (e) {
      setError(errText(e));
    } finally {
      setLoading(false);
    }
  }, []);
  useEffect(() => {
    void reload();
  }, [reload]);
  return { loading, connected, error, repos, reload };
}

export type GitHubRepoList = ReturnType<typeof useGitHubRepos>;

const keyOf = (r: GitHubRepo) => `${r.account} ${r.id}`;

/** A searchable list of the GitHub accounts' repositories. */
function GitHubRepoPicker({
  github,
  value,
  account,
  exclude,
  onPick,
  label,
}: {
  github: GitHubRepoList;
  exclude: Pick<EnvironmentRepo, "repo">[];
  value: string;
  account: string;
  onPick: (repo: string, account: string) => void;
  label: string;
}) {
  const id = normalizeRepo(value).toLowerCase();
  const picked =
    github.repos.find((r) => r.id.toLowerCase() === id && r.account === account) ??
    github.repos.find((r) => r.id.toLowerCase() === id);
  // It holds the chosen repository's name once one is picked, which must not
  // narrow the list to that one.
  const [search, setSearch] = useState(picked?.full_name ?? "");
  const q = search === picked?.full_name ? "" : search.trim().toLowerCase();
  const taken = new Set(exclude.map((r) => normalizeRepo(r.repo).toLowerCase()));
  const shown = github.repos.filter(
    (r) => !taken.has(r.id.toLowerCase()) && [r.full_name, r.description, r.account, r.language].some((v) => v?.toLowerCase().includes(q)),
  );
  const severalAccounts = new Set(github.repos.map((r) => r.account)).size > 1;

  return (
    <ComboBox
      aria-label={label}
      menuTrigger="focus"
      allowsEmptyCollection
      defaultFilter={() => true}
      inputValue={search}
      onInputChange={setSearch}
      value={picked ? keyOf(picked) : null}
      onChange={(key) => {
        const r = github.repos.find((r) => keyOf(r) === key);
        if (!r) return;
        setSearch(r.full_name);
        onPick(r.id, r.account);
      }}
      className="group relative min-w-0 flex-1"
    >
      <Search className="pointer-events-none absolute top-1/2 left-3 h-5 w-5 -translate-y-1/2 text-ink-3" />
      <ComboInput
        loaded={!github.loading}
        placeholder={github.loading ? "Loading…" : "Search repositories..."}
        className="ui-input w-full pr-10 pl-10"
      />
      <Button className="absolute top-0 right-0 flex h-11 w-10 cursor-pointer items-center justify-center text-ink-2 outline-none">
        <ChevronDown className="h-4 w-4 transition-transform duration-150 group-data-open:rotate-180" />
      </Button>
      <Popover
        placement="bottom start"
        offset={4}
        className="w-(--trigger-width) min-w-[min(440px,90vw)] border border-line-2 bg-bg text-ink shadow-lg outline-none"
      >
        <ListBox
          className="max-h-[260px] divide-y divide-line overflow-y-auto outline-none"
          renderEmptyState={() => (
            <div className="px-4 py-6 text-center text-ui-body text-ink-3">No matching repositories.</div>
          )}
        >
          {shown.map((r) => (
            <ListBoxItem
              key={keyOf(r)}
              id={keyOf(r)}
              textValue={r.full_name}
              className="flex cursor-pointer items-center justify-between gap-3 px-3.5 py-2.5 outline-none select-none data-focused:bg-surface-2 data-hovered:bg-surface-2"
            >
              {({ isSelected }) => (
                <>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5 font-mono text-ui-body font-medium text-ink">
                      {r.private && <Lock className="h-4 w-4 shrink-0 text-ink-3" />}
                      <span className="truncate">{r.full_name}</span>
                    </div>
                    <div className="truncate text-ui-meta text-ink-3 empty:hidden">
                      {r.used_by?.length ? `Used by ${r.used_by.join(", ")}` : r.description}
                    </div>
                  </div>
                  {severalAccounts && <span className="shrink-0 font-mono text-ui-meta text-ink-3">{r.account}</span>}
                  {isSelected && <Check className="h-4 w-4 shrink-0 text-accent" />}
                </>
              )}
            </ListBoxItem>
          ))}
        </ListBox>
        <button
          type="button"
          onClick={() => void github.reload()}
          className="flex w-full items-center gap-1.5 border-t border-line px-3.5 py-2 text-left text-ui-meta text-ink-3 hover:text-ink"
        >
          <RefreshCw className={`h-4 w-4 ${github.loading ? "opacity-45" : ""}`} />
          Refresh
        </button>
      </Popover>
    </ComboBox>
  );
}

/** A repository, picked from GitHub or typed as a URL. */
export function RepoInput({
  github,
  custom,
  value,
  account = "",
  exclude = [],
  onChange,
  label,
}: {
  github: GitHubRepoList;
  custom: boolean;
  /** The repositories already chosen, which aren't offered again. */
  exclude?: Pick<EnvironmentRepo, "repo">[];
  value: string;
  account?: string | undefined;
  /** account is "" for a typed URL. */
  onChange: (repo: string, account: string) => void;
  label: string;
}) {
  if (custom) {
    return (
      <input
        type="text"
        aria-label={`${label} URL`}
        value={value}
        onChange={(e) => onChange(e.target.value, "")}
        placeholder="https://github.com/owner/repo"
        className="ui-input w-full min-w-0 flex-1"
      />
    );
  }
  return <GitHubRepoPicker github={github} value={value} account={account} exclude={exclude} onPick={onChange} label={label} />;
}

/** Where a repository goes: a folder under /workspace, or empty for /workspace itself. */
export function FolderInput({ value, onChange, className = "" }: { value: string; onChange: (folder: string) => void; className?: string }) {
  return (
    <span className={`ui-input flex w-full items-center focus-within:border-accent-line ${className}`}>
      <span className="text-ink-3">/workspace/</span>
      <input
        type="text"
        aria-label="Folder in /workspace"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder="folder (optional)"
        className="h-full min-w-0 flex-1 bg-transparent placeholder-ink-3 outline-none"
      />
    </span>
  );
}
