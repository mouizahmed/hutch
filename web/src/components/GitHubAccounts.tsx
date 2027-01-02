import { SkeletonField, SkeletonIcon, SkeletonLine } from "./Loading";
import { SkeletonCard } from "./Sections";
import { useState } from "react";
import { api, type GitHubAccount } from "../lib/api";
import { useAction } from "../lib/hooks";
import { InlineKeyInput } from "./AuthForms";
import { OAuthLoginModal } from "./OAuthWizard";
import {
  AgentIcon,
  PixelChevronRight as ChevronRight,
  PixelStar as Star,
  PixelStarFilled as StarFilled,
  PixelTrash as Trash2,
} from "./PixelIcons";

const field = "ui-input w-full";
const iconButton =
  "inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-bg hover:text-ink disabled:opacity-45";

/**
 * GitHubAccounts is the Agents page's list of GitHub accounts, apart from the
 * credential profiles: each one's login, and the name and email its boxes commit
 * as. The starred one is the main account, which boxes without an environment use unless another is chosen.
 */
export function GitHubAccounts({
  accounts,
  onChanged,
  onNotify,
}: {
  accounts: GitHubAccount[];
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [signingIn, setSigningIn] = useState(false);
  const signedIn = (login: string, linked: string[] = []) => {
    onNotify(
      `Signed in to ${login}${linked.length > 0 ? `, and linked ${linked.length === 1 ? linked[0] : `${linked.length} environments`} to it` : ""}`,
    );
    void onChanged();
  };
  return (
    <div className="overflow-hidden rounded-[2px] bg-surface">
      {signingIn && (
        <OAuthLoginModal
          initialAdapter="gh"
          onClose={() => setSigningIn(false)}
          onDone={(entry) => {
            setSigningIn(false);
            signedIn(entry.account ?? "GitHub", entry.linked);
          }}
        />
      )}
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">GitHub accounts</h2>
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setSigningIn(true)}
            className="inline-flex ui-button-secondary items-center bg-bg px-3.5"
          >
            Sign in
          </button>
          <InlineKeyInput
            label="GitHub token"
            seal={(token) => api.addGitHubAccount(token)}
            onSealed={(in_) => signedIn(in_.login, in_.linked)}
          />
        </div>
      </div>
      <div className="divide-y-2 divide-bg">
        {accounts.length === 0 ? (
          <div className="px-5 py-2 text-ui-body text-ink-3">
            No GitHub account signed in: boxes can&apos;t push or clone private repositories.
          </div>
        ) : (
          accounts.map((a) => (
            <AccountRow
              key={a.login}
              account={a}
              alone={accounts.length === 1}
              onChanged={onChanged}
              onNotify={onNotify}
            />
          ))
        )}
      </div>
    </div>
  );
}

function AccountRow({
  account,
  alone,
  onChanged,
  onNotify,
}: {
  account: GitHubAccount;
  /** There's no other account, so the main one can be removed. */
  alone: boolean;
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [open, setOpen] = useState(false);
  const [name, setName] = useState(account.git_name);
  const [email, setEmail] = useState(account.git_email);
  const { busy, error, run } = useAction();
  const dirty = name.trim() !== account.git_name || email.trim() !== account.git_email;

  const act = (fallback: string, done: string, action: () => Promise<unknown>) =>
    run(fallback, async () => {
      await action();
      onNotify(done);
      await onChanged();
    });
  const save = (e: React.SubmitEvent) => {
    e.preventDefault();
    if (!dirty || !name.trim() || !email.trim() || busy) return;
    void act("Failed to save the name and email", `${account.login} commits as ${name.trim()}`, () =>
      api.updateGitHubAccount(account.login, { git_name: name.trim(), git_email: email.trim() }),
    );
  };
  const remove = () => {
    if (!window.confirm(`Sign out of the GitHub account ${account.login}? Boxes lose its login at once.`)) return;
    void act(`Failed to remove ${account.login}`, `Signed out of ${account.login}`, () =>
      api.removeGitHubAccount(account.login),
    );
  };

  return (
    <div>
      <div className="flex flex-wrap items-center justify-between gap-3 px-5 py-2 transition-colors hover:bg-surface-2">
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
          className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
        >
          <ChevronRight className={`h-5 w-5 shrink-0 text-ink-3 transition-transform ${open ? "rotate-90" : ""}`} />
          <AgentIcon agent="gh" className="h-6 w-6 shrink-0 text-ink-2" />
          <span className="text-ui-body font-medium text-ink">{account.login}</span>
          <span className="truncate text-ui-meta text-ink-3">
            commits as {account.git_name} &lt;{account.git_email}&gt;
          </span>
        </button>
        <div className="flex items-center gap-1">
          <button
            type="button"
            aria-pressed={account.main ?? false}
            aria-label={account.main ? "Main account" : `Make ${account.login} the main account`}
            title={account.main ? "Main account: new environments and boxes without one use it" : "Make main account"}
            disabled={busy || account.main}
            onClick={() =>
              void act("Failed to set the main account", `${account.login} is the main GitHub account`, () =>
                api.setMainGitHubAccount(account.login),
              )
            }
            className={`${iconButton} ${account.main ? "cursor-default disabled:opacity-100" : ""}`}
          >
            {account.main ? <StarFilled className="h-6 w-6 text-accent" /> : <Star className="h-6 w-6" />}
          </button>
          <button
            type="button"
            aria-label={`Sign out of ${account.login}`}
            title={account.main && !alone ? "Make another account the main one first" : "Sign out"}
            disabled={busy || (account.main && !alone)}
            onClick={remove}
            className={`${iconButton} hover:border-err-line hover:bg-err-bg hover:text-err`}
          >
            <Trash2 className="h-6 w-6" />
          </button>
        </div>
      </div>
      {error && <div className="px-5 pb-2 text-ui-meta text-err">{error}</div>}
      {open && (
        <form onSubmit={save} className="ui-form border-t border-line px-5 pt-3 pb-3" autoComplete="off">
          <div className="grid items-end gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]">
            <label className="block">
              <span className="ui-label">Commit name</span>
              <input value={name} onChange={(e) => setName(e.target.value)} className={field} spellCheck={false} />
            </label>
            <label className="block">
              <span className="ui-label">Commit email</span>
              <input
                value={email}
                onChange={(e) => setEmail(e.target.value)}
                className={field}
                inputMode="email"
                spellCheck={false}
              />
            </label>
            <button
              type="submit"
              disabled={!dirty || !name.trim() || !email.trim() || busy}
              className="ui-button-secondary px-3.5 disabled:opacity-45"
            >
              {busy ? "Saving..." : "Save"}
            </button>
          </div>
        </form>
      )}
    </div>
  );
}

/** What the GitHub tab looks like while its accounts load. */
export function GitHubSkeleton() {
  return (
    <div role="status" aria-label="Loading GitHub accounts">
      <SkeletonCard title="GitHub accounts" action={<SkeletonField width="84px" />}>
        <div className="flex items-center justify-between gap-3 px-5 py-2">
          <div className="flex min-w-0 flex-1 items-center gap-2.5">
            <SkeletonLine width="20px" className="h-5" />
            <SkeletonLine width="24px" className="h-6" />
            <SkeletonLine width="88px" />
            <SkeletonLine width="240px" className="opacity-60 max-sm:hidden" />
          </div>
          <div className="flex items-center gap-1">
            <SkeletonIcon />
            <SkeletonIcon />
          </div>
        </div>
      </SkeletonCard>
    </div>
  );
}
