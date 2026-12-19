import { SkeletonLine } from "./Loading";
import { useState } from "react";
import { api, type CredentialProfile, type GitHubAccount } from "../lib/api";
import { useAction } from "../lib/hooks";
import { InlineKeyInput } from "./AuthForms";
import { OAuthLoginModal } from "./OAuthWizard";
import { PixelSelect } from "./PixelSelect";
import {
  AgentIcon,
  PixelChevronRight as ChevronRight,
  PixelStar as Star,
  PixelStarFilled as StarFilled,
  PixelTrash as Trash2,
} from "./PixelIcons";

const field =
  "h-9 w-full rounded-[2px] border border-line-2 bg-bg px-3 font-mono text-[12.5px] text-ink placeholder-ink-3";
const iconButton =
  "inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors hover:border-line-2 hover:bg-surface-2 hover:text-ink disabled:opacity-45";

/**
 * GitHubAccounts is the Agents page's list of GitHub accounts, apart from the
 * credential profiles: each one's login, the name and email its boxes commit
 * as, and the profile its projects take. The starred one is the main account,
 * which boxes without a project use.
 */
export function GitHubAccounts({
  accounts,
  profiles,
  onChanged,
  onNotify,
}: {
  accounts: GitHubAccount[];
  profiles: CredentialProfile[];
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [signingIn, setSigningIn] = useState(false);
  const signedIn = (login: string, linked: string[] = []) => {
    onNotify(
      `Signed in to ${login}${linked.length > 0 ? `, and linked ${linked.length === 1 ? linked[0] : `${linked.length} projects`} to it` : ""}`,
    );
    void onChanged();
  };
  return (
    <div className="overflow-hidden rounded-[2px] border border-line bg-surface">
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
      <div className="flex min-h-[48px] flex-wrap items-center justify-between gap-2 border-b border-line px-5 py-2">
        <h2 className="text-[13px] font-medium text-ink">GitHub accounts</h2>
        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setSigningIn(true)}
            className="inline-flex h-11 rounded-[2px] text-[12.5px] font-medium border border-line-2 text-ink hover:border-line-strong hover:bg-surface-2 items-center bg-bg px-3.5"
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
      <div className="divide-y divide-line">
        {accounts.length === 0 ? (
          <div className="px-5 py-2 text-[12.5px] text-ink-3">
            No GitHub account signed in: boxes can&apos;t push or clone private repositories.
          </div>
        ) : (
          accounts.map((a) => (
            <AccountRow
              key={a.login}
              account={a}
              alone={accounts.length === 1}
              profiles={profiles}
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
  profiles,
  onChanged,
  onNotify,
}: {
  account: GitHubAccount;
  /** There's no other account, so the main one can be removed. */
  alone: boolean;
  profiles: CredentialProfile[];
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
    <div className="px-5 py-2">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
          className="flex min-w-0 flex-1 items-center gap-2.5 text-left"
        >
          <ChevronRight className={`h-5 w-5 shrink-0 text-ink-3 transition-transform ${open ? "rotate-90" : ""}`} />
          <AgentIcon agent="gh" className="h-5 w-5 shrink-0 text-ink-2" />
          <span className="text-[13.5px] font-medium text-ink">{account.login}</span>
          <span className="truncate text-[12px] text-ink-3">
            commits as {account.git_name} &lt;{account.git_email}&gt;
            {account.profile ? ` · profile ${account.profile}` : ""}
          </span>
        </button>
        <div className="flex items-center gap-1">
          <button
            type="button"
            aria-pressed={account.main ?? false}
            aria-label={account.main ? "Main account" : `Make ${account.login} the main account`}
            title={account.main ? "Main account: boxes without a project use it" : "Make main account"}
            disabled={busy || account.main}
            onClick={() =>
              void act("Failed to set the main account", `${account.login} is the main GitHub account`, () =>
                api.setMainGitHubAccount(account.login),
              )
            }
            className={`${iconButton} ${account.main ? "cursor-default text-accent disabled:opacity-100" : ""}`}
          >
            {account.main ? <StarFilled className="h-5 w-5" /> : <Star className="h-5 w-5" />}
          </button>
          <button
            type="button"
            aria-label={`Sign out of ${account.login}`}
            title={account.main && !alone ? "Make another account the main one first" : "Sign out"}
            disabled={busy || (account.main && !alone)}
            onClick={remove}
            className={`${iconButton} hover:border-err-line hover:bg-err-bg hover:text-err`}
          >
            <Trash2 className="h-5 w-5" />
          </button>
        </div>
      </div>
      {error && <div className="mt-1 text-[12px] text-err">{error}</div>}
      {open && (
        <form onSubmit={save} className="space-y-3 pt-3 pb-2" autoComplete="off">
          <div className="grid items-end gap-2 sm:grid-cols-[minmax(0,1fr)_minmax(0,1fr)_auto]">
            <label className="block space-y-1 text-[11.5px] text-ink-3">
              <span>Commit name</span>
              <input value={name} onChange={(e) => setName(e.target.value)} className={field} spellCheck={false} />
            </label>
            <label className="block space-y-1 text-[11.5px] text-ink-3">
              <span>Commit email</span>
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
              className="h-9 rounded-[2px] border border-line-2 px-3.5 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
            >
              {busy ? "Saving..." : "Save"}
            </button>
          </div>
          {(profiles.length > 1 || account.profile) && (
            <div className="max-w-[320px] space-y-1 text-[11.5px] text-ink-3">
              <span>Default credential profile for its projects</span>
              <PixelSelect
                ariaLabel={`Credential profile of ${account.login}'s projects`}
                value={account.profile ?? ""}
                onChange={(v) =>
                  void act(
                    "Failed to set the profile",
                    v ? `${account.login}'s projects take the profile ${v}` : `${account.login}'s projects take the default profile`,
                    () => api.updateGitHubAccount(account.login, { profile: v }),
                  )
                }
                options={[
                  { value: "", label: `Follow default (${profiles.find((p) => p.default)?.name ?? "default"})` },
                  ...profiles.map((p) => ({ value: p.name, label: p.name })),
                ]}
              />
            </div>
          )}
        </form>
      )}
    </div>
  );
}

/** What the GitHub tab looks like while its accounts load. */
export function GitHubSkeleton() {
  return (
    <div role="status" aria-label="Loading GitHub accounts" className="rounded-[2px] border border-line bg-surface">
      <div className="flex min-h-[48px] items-center justify-between gap-2 border-b border-line px-5 py-2">
        <SkeletonLine width="116px" className="h-[14px]" />
        <div className="flex items-center gap-2">
          <SkeletonLine width="72px" className="!h-11" />
          <SkeletonLine width="38.5px" className="!h-11" />
        </div>
      </div>
      <div className="divide-y divide-line">
        {[0, 1].map((i) => (
          <div key={i} className="flex items-center justify-between gap-3 px-5 py-2">
            <div className="flex min-w-0 flex-1 items-center gap-2.5">
              <SkeletonLine width="20px" className="!h-5" />
              <SkeletonLine width="20px" className="!h-5" />
              <SkeletonLine width={i ? "132px" : "88px"} className="h-[13px]" />
              <SkeletonLine width="240px" className="h-[11px] opacity-60 max-sm:hidden" />
            </div>
            <SkeletonLine width="60px" className="!h-8" />
          </div>
        ))}
      </div>
    </div>
  );
}
