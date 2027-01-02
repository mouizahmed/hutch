// Pure helpers and request builders for environments. Only type imports, so
// node can test it.
import type { CreateEnvironment, Environment, EnvironmentGitHubAccount, EnvironmentRepo, GitHubRepo, GitRepo } from "./api.ts";

export const RECIPE_FILES = ["on-create.sh", "Dockerfile", "hutch.toml", "verify.sh", "services"] as const;

/** hutch.toml with desktop on or off: a top-level key, so before the first table. */
export function withDesktop(toml: string, on: boolean): string {
  const line = `desktop = ${on}`;
  const table = toml.search(/^\s*\[/m);
  const top = table < 0 ? toml : toml.slice(0, table);
  const rest = toml.slice(top.length);
  if (/^\s*desktop\s*=/m.test(top)) return top.replace(/^(\s*)desktop\s*=\s*\w+/m, `$1${line}`) + rest;
  return `${(top.trim() ? top : "version = 1\n").trimEnd()}\n${line}\n${rest}`;
}

/** A repository as hutchd names it (host/owner/repo) from a URL or name as typed. */
export function normalizeRepo(raw: string): string {
  let s = raw.trim();
  if (!s) return "";
  const proto = s.indexOf("://");
  if (proto >= 0) {
    s = s.slice(proto + 3);
  } else {
    const colon = s.indexOf(":");
    if (colon >= 0 && !s.slice(0, colon).includes("/")) s = s.slice(0, colon) + "/" + s.slice(colon + 1);
  }
  const slash = s.indexOf("/");
  const at = s.indexOf("@");
  if (at >= 0 && (slash === -1 || at < slash)) s = s.slice(at + 1);
  s = s.replace(/\/+$/, "").replace(/\.git$/, "");
  const first = s.indexOf("/");
  return first >= 0 ? s.slice(0, first).toLowerCase() + s.slice(first) : s.toLowerCase();
}

/** The same, or "" while what's typed isn't a remote repository yet. */
export function remoteRepo(raw: string): string {
  const repo = normalizeRepo(raw);
  const parts = repo.split("/");
  return parts.length >= 3 && parts.every(Boolean) && /^[^.\s].*\.[^.]+$/.test(parts[0] ?? "") && !/\s/.test(repo) ? repo : "";
}

export const isGitHubRepo = (repo: string) => /^github\.com\/[^/]+\/[^/]+$/.test(repo);

/** "owner/repo" for a github.com repository; others keep their host. */
export const shortRepo = (repo: string) => repo.replace(/^github\.com\//, "");

/**
 * What a list of repositories says about whose it is. account is the one it
 * lists, empty for every account's; from is where that one comes from. Without
 * from, nothing is said about which boxes use it.
 */
export function accountNote(account: string, accounts: number, from?: "environment" | "box"): string[] {
  if (accounts === 0) return [];
  if (!account) return accounts > 1 ? ["Repositories every signed-in account can see. No account is set here, so boxes can't push to them."] : [];
  const whose = `Repositories ${account} can see.`;
  if (accounts === 1 || !from) return [whose];
  const used = {
    environment: "All the environment's boxes use that account.",
    box: "It's the account of this box's environment.",
  }[from];
  return [`${whose} ${used}`, `To use another account's, make a separate environment or invite ${account} on GitHub.`];
}

/** What adding a repository as account does to a box without an environment, which uses was; "" is none. */
export function boxAccountNote(account: string, was: string): string {
  if (!account) return `Without an account the box can only clone public repositories, and can't push.${was ? ` Adding one takes ${was} from it.` : ""}`;
  if (account === was) return `Repositories ${account} can see. The box uses that account.`;
  return `Repositories ${account} can see. Adding one gives the box that account${was ? `, instead of ${was}` : ", to clone, push and commit as"}.`;
}

const listed = (repo: string, repos: GitHubRepo[], account: string) =>
  repos.find((r) => r.account === account && r.id.toLowerCase() === normalizeRepo(repo).toLowerCase());

/** Whether account is known to read a repository and not push to it. */
export const readOnly = (repo: string, repos: GitHubRepo[], account: string) => listed(repo, repos, account)?.can_push === false;

/** Whether a repository was picked from account's list: a pasted URL isn't the list's id. */
export const pickedFrom = (repo: string, repos: GitHubRepo[], account: string) => listed(repo, repos, account)?.id === repo;

/** What an account can't do with an environment's repositories, undefined for nothing. */
export function accessNote(a: EnvironmentGitHubAccount | undefined, who = ""): string | undefined {
  if (a?.access !== "none" && a?.access !== "read") return undefined;
  return `${who ? `${who} can't` : "Can't"} ${a.access === "none" ? "see" : "push to"} ${a.repos?.join(", ")}`;
}

/** The folder a repository is mounted in by default: its name. */
export const repoName = (repo: string) => normalizeRepo(repo).split("/").at(-1) ?? "";

/** A mount path as typed, relative to /workspace; "." is /workspace itself. */
export function cleanPath(path: string): string {
  const p = path
    .trim()
    .replace(/^\/workspace(?=\/|$)/, "")
    .replace(/^(\.?\/)+|\/+$/g, "");
  return p || ".";
}

export const workspacePath = (path: string) => (cleanPath(path) === "." ? "/workspace" : `/workspace/${cleanPath(path)}`);

/** What's wrong with a set of repositories and their mount paths, "" when nothing is. */
export function reposProblem(repos: EnvironmentRepo[]): string {
  const paths = new Set<string>();
  const names = new Set<string>();
  for (const r of repos) {
    const p = cleanPath(r.path);
    const name = normalizeRepo(r.repo).toLowerCase();
    if (p.split("/").includes("..")) return `${p} leaves /workspace.`;
    if (names.has(name)) return `${shortRepo(name)} is here twice.`;
    if (paths.has(p)) return `Two repositories are at ${workspacePath(p)}.`;
    names.add(name);
    paths.add(p);
  }
  return "";
}

/** An environment's repositories in one line; hutchd lists the one at /workspace first. */
export const repoSummary = (repos: EnvironmentRepo[]) => repos.map((r) => shortRepo(r.repo)).join(", ") || "no repository";

/** A slug hutchd accepts: lowercase letters, digits and single hyphens, up to 40. */
export function slugify(name: string): string {
  return name.toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-+|-+$/g, "").slice(0, 40).replace(/-+$/, "");
}

/** base, or base-2, base-3… when an environment already has it. */
export function freeSlug(base: string, taken: readonly string[]): string {
  if (!base || !taken.includes(base)) return base;
  let n = 2;
  while (taken.includes(`${base}-${n}`)) n++;
  return `${base}-${n}`;
}

/** Why the template is out of date, in a sentence. */
export function staleSummary(reasons: string[] | undefined, version: number | undefined): string {
  const since = version ? ` since v${version}` : " since the last template";
  const r = reasons ?? [];
  if (r.length === 0) return `The configuration changed${since}.`;
  const last = r.at(-1) ?? "";
  const list = r.length === 1 ? last : `${r.slice(0, -1).join(", ")} and ${last}`;
  return `${list.charAt(0).toUpperCase()}${list.slice(1)} changed${since}.`;
}

/** Whether a box was made from an older configuration than its environment's. */
export function olderConfig(box: { config_version?: number | undefined }, env: { config_version: number } | undefined): boolean {
  return !!env && box.config_version !== undefined && box.config_version < env.config_version;
}

/** The commits a template version was built from, in one line. */
export function commitSummary(t: { commits?: Record<string, string> | undefined }): string {
  const entries = Object.entries(t.commits ?? {});
  const [first] = entries;
  if (!first) return "—";
  if (entries.length === 1 && first[0] === ".") return first[1].slice(0, 12);
  return entries.map(([path, sha]) => (path === "." ? sha.slice(0, 7) : `${path} ${sha.slice(0, 7)}`)).join(", ");
}

/** Example setup commands for repositories at paths: they run in /workspace, so
 * one elsewhere has to be entered first. */
export const setupExample = (paths: string[]) =>
  (paths.length ? paths : ["."]).map((p) => (p === "." ? "npm install" : `(cd ${p} && npm install)`)).join("\n");

/** The refs chosen for one build. An empty one is the default branch, which has to
 * be said: left out, the repository's saved ref is built. */
export const buildRefs = (refs: Record<string, string>) =>
  Object.fromEntries(Object.entries(refs).map(([path, ref]) => [path, ref.trim() || "remote"]));

/** "hutch-default" for ghcr.io/me/hutch-default@sha256:…. */
export const imageName = (image: string | undefined) => image?.split("@")[0]?.split("/").at(-1) ?? "default";

/** The body of POST /v1/environments: tidy paths, and nothing empty. */
export function createEnvironmentBody({ repos, recipe, ...rest }: CreateEnvironment): CreateEnvironment {
  const body: CreateEnvironment = {
    ...rest,
    repos: (repos ?? []).map((r) => ({
      repo: r.repo.trim(),
      path: cleanPath(r.path),
      ...(r.ref?.trim() ? { ref: r.ref.trim() } : {}),
    })),
  };
  const files = Object.entries(recipe ?? {}).filter(([, text]) => text.trim());
  if (files.length > 0) body.recipe = Object.fromEntries(files);
  return body;
}

export function gitURL(repo: GitRepo, sub: string, query: Record<string, string> = {}) {
  const box = typeof repo === "string" ? repo : repo.box;
  const q = new URLSearchParams(query);
  if (typeof repo !== "string") {
    if (repo.wt) q.set("wt", repo.wt);
    if (repo.repo) q.set("repo", repo.repo);
  }
  const qs = q.toString();
  return `/v1/boxes/${encodeURIComponent(box)}/git/${sub}${qs ? `?${qs}` : ""}`;
}

export const environmentURL = (id: string, sub = "") => `/v1/environments/${encodeURIComponent(id)}${sub}`;

export function recipeFileURL(id: string, path: string, revision = 0) {
  const q = new URLSearchParams({ path });
  if (revision) q.set("revision", String(revision));
  return environmentURL(id, `/recipe/file?${q}`);
}

export const environmentRepoURL = (id: string, path: string) =>
  environmentURL(id, `/repos?${new URLSearchParams({ path })}`);

/** The paths a box's Git page offers: what its status reports, else its environment's. */
export function gitRepoPaths(reported: string[] | undefined, env: Pick<Environment, "repos"> | undefined): string[] {
  return reported?.length ? reported : (env?.repos ?? []).map((r) => r.path);
}
