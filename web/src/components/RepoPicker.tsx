import { useCallback, useEffect, useState } from "react";
import { Button, ComboBox, ListBox, ListBoxItem, Popover } from "react-aria-components";
import { api, errText, type EnvironmentRepo, type GitHubRepo } from "../lib/api";
import { accountNote, normalizeRepo, readOnly, remoteRepo } from "../lib/environments";
import { mainFirst } from "../lib/hooks";
import { ComboInput } from "./ComboInput";
import { SkeletonText } from "./Loading";
import {
  AgentIcon,
  PixelCheck as Check,
  PixelChevronDown as ChevronDown,
  PixelLock as Lock,
  PixelRefresh as RefreshCw,
  PixelSearch as Search,
} from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";

export function useGitHubRepos() {
  const [loading, setLoading] = useState(true);
  const [connected, setConnected] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [repos, setRepos] = useState<GitHubRepo[]>([]);
  // The signed-in accounts' names, the main one first.
  const [accounts, setAccounts] = useState<string[]>([]);
  const reload = useCallback(async () => {
    setLoading(true);
    setError(null);
    try {
      const [res, signedIn] = await Promise.all([api.listGitHubRepos(), api.listGitHubAccounts()]);
      setAccounts(mainFirst(signedIn));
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
  return { loading, connected, error, repos, accounts, reload };
}

export type GitHubRepoList = ReturnType<typeof useGitHubRepos>;

const keyOf = (r: GitHubRepo) => `${r.account} ${r.id}`;

/** One of the signed-in GitHub accounts, or with none, "" for None. */
export function AccountSelect({
  accounts,
  value,
  none = false,
  onChange,
  className,
}: {
  accounts: string[];
  value: string;
  none?: boolean;
  onChange: (account: string) => void;
  className?: string;
}) {
  return (
    <PixelSelect
      ariaLabel="GitHub account"
      icon={<AgentIcon agent="gh" />}
      value={value}
      onChange={onChange}
      options={[...(none ? [{ value: "", label: "None" }] : []), ...accounts.map((login) => ({ value: login, label: login }))]}
      {...(className ? { className } : {})}
    />
  );
}

/** Whose repositories the dialog's list shows. */
export function AccountNote({ github, account = "", from }: { github: GitHubRepoList; account?: string | undefined; from?: Parameters<typeof accountNote>[2] }) {
  const lines = accountNote(account, github.accounts.length, from);
  if (lines.length === 0) return null;
  return (
    <div className="text-ui-meta text-ink-3">
      {lines.map((line) => (
        <p key={line}>{line}</p>
      ))}
    </div>
  );
}

/** A repository: one an account can see, found by searching, or any Git URL. */
export function RepoInput({
  github,
  value,
  account = "",
  exclude = [],
  onChange,
  label,
}: {
  github: GitHubRepoList;
  /** As typed, so it may not be a repository yet: see remoteRepo. */
  value: string;
  /** The account whose repositories are offered; every one's without it. */
  account?: string | undefined;
  /** The repositories already chosen, which aren't offered again. */
  exclude?: Pick<EnvironmentRepo, "repo">[];
  onChange: (repo: string) => void;
  label: string;
}) {
  // What's in the box while it's being edited; null shows the value.
  const [typed, setTyped] = useState<string | null>(null);
  const set = (text: string) => {
    setTyped(text);
    onChange(text);
  };
  return (
    <div className="min-w-0">
      {!github.loading && !github.connected ? (
        <input
          type="text"
          aria-label={`${label} URL`}
          value={value}
          onChange={(e) => set(e.target.value)}
          onBlur={() => setTyped(null)}
          placeholder="https://github.com/owner/repo"
          className="ui-input w-full"
        />
      ) : (
        <RepoSearch {...{ github, value, account, exclude, label, typed, setTyped, onChange }} />
      )}
      {typed === null && value.trim() && !remoteRepo(value) && (
        <p className="mt-1 text-ui-meta text-err">{github.connected ? "Pick a repository from the list, or paste its Git URL." : "That isn't a Git URL."}</p>
      )}
      {readOnly(value, github.repos, account) && <p className="mt-1 text-ui-meta text-warn">Read only: {account} can&apos;t push to it</p>}
    </div>
  );
}

function RepoSearch({
  github,
  value,
  account,
  exclude,
  label,
  typed,
  setTyped,
  onChange,
}: {
  github: GitHubRepoList;
  value: string;
  account: string;
  exclude: Pick<EnvironmentRepo, "repo">[];
  label: string;
  typed: string | null;
  setTyped: (text: string | null) => void;
  onChange: (repo: string) => void;
}) {
  const repos = github.repos.filter((r) => !account || r.account === account);
  const url = remoteRepo(typed ?? "").toLowerCase();
  // A URL stays as it's typed until the box is left.
  const picked = url ? undefined : repos.find((r) => r.id.toLowerCase() === normalizeRepo(value).toLowerCase());
  const shownText = typed ?? picked?.full_name ?? value;
  // The chosen repository's name must not narrow the list to that one.
  const q = shownText === picked?.full_name ? "" : url || shownText.trim().toLowerCase();
  const taken = new Set(exclude.map((r) => normalizeRepo(r.repo).toLowerCase()));
  const shown = repos.filter(
    (r) => !taken.has(r.id.toLowerCase()) && [r.id, r.description, r.account, r.language].some((v) => v?.toLowerCase().includes(q)),
  );
  const severalAccounts = new Set(repos.map((r) => r.account)).size > 1;

  return (
    <ComboBox
      aria-label={label}
      menuTrigger="focus"
      allowsCustomValue
      allowsEmptyCollection
      defaultFilter={() => true}
      inputValue={shownText}
      onInputChange={(text) => {
        setTyped(text);
        onChange(repos.find((r) => r.full_name === text)?.id ?? text);
      }}
      value={picked ? keyOf(picked) : null}
      onChange={(key) => {
        const r = repos.find((r) => keyOf(r) === key);
        if (!r) return;
        setTyped(r.full_name);
        onChange(r.id);
      }}
      onBlur={() => setTyped(null)}
      className="group relative w-full"
    >
      <Search className="pointer-events-none absolute top-1/2 left-3 h-5 w-5 -translate-y-1/2 text-ink-3" />
      <ComboInput
        loaded={!github.loading}
        placeholder={github.loading ? "Loading…" : "Search GitHub or paste a Git URL"}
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
            <div className="px-3.5 py-3 text-ui-meta text-ink-2">
              {url ? (
                <>
                  Use <span className="font-mono break-all text-ink">{url}</span>
                </>
              ) : github.loading && !github.repos.length ? (
                <SkeletonText lines={4} label="Loading repositories" className="py-1" />
              ) : (
                "No matching repositories. Paste a Git URL to use another one."
              )}
            </div>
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
                  {!r.can_push && <span className="shrink-0 text-ui-meta text-ink-3">read only</span>}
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

/** Where a repository goes: a folder under /workspace, or empty for /workspace itself. */
export function FolderInput({ value, onChange, className = "" }: { value: string; onChange: (folder: string) => void; className?: string }) {
  return (
    <span className={`ui-input focus-box flex w-full items-center ${className}`}>
      <span className="text-ink-3">/workspace/</span>
      <input
        type="text"
        aria-label="Folder in /workspace"
        value={value}
        onChange={(e) => onChange(e.target.value)}
        placeholder="folder (optional)"
        className="h-full min-w-0 flex-1 bg-transparent placeholder-ink-3"
      />
    </span>
  );
}
