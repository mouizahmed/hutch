import assert from "node:assert/strict";
import type { GitHubRepo } from "./api.ts";
import { test } from "node:test";
import { accessNote, accountNote,
  boxAccountNote, pickedFrom, readOnly, cleanPath, createEnvironmentBody, buildRefs, freeSlug, normalizeRepo, remoteRepo, reposProblem, slugify, withDesktop } from "./environments.ts";

test("repository names are normalized", () => {
  assert.equal(normalizeRepo("git@GitHub.com:Acme/App.git"), "github.com/Acme/App");
  assert.equal(normalizeRepo("https://github.com/acme/app/"), "github.com/acme/app");
});

test("a repository is told from a search", () => {
  assert.equal(remoteRepo(" https://GitLab.com/acme/tools/app.git "), "gitlab.com/acme/tools/app");
  assert.equal(remoteRepo("git@github.com:acme/app.git"), "github.com/acme/app");
  for (const typed of ["", "app", "acme/app", "acme/next.js", "https://github.com/acme/", "my app.com/a/b", "localhost/a/b"]) {
    assert.equal(remoteRepo(typed), "", typed);
  }
});

test("mount paths are relative to /workspace", () => {
  assert.equal(cleanPath(""), ".");
  assert.equal(cleanPath("/workspace"), ".");
  assert.equal(cleanPath("/workspace/private/"), "private");
  assert.equal(cleanPath("./web"), "web");
  assert.equal(cleanPath(".hutch"), ".hutch");
  const at = (repo: string, path: string) => ({ repo, path });
  assert.equal(reposProblem([at("a.com/b/c", "."), at("a.com/b/d", "private")]), "");
  assert.match(reposProblem([at("a.com/b/c", "a"), at("a.com/b/d", "/workspace/a")]), /Two repositories/);
  assert.match(reposProblem([at("a.com/b/c", "../a")]), /leaves/);
  assert.match(reposProblem([at("github.com/b/c", "."), at("https://github.com/B/C.git", "c")]), /b\/c is here twice/);
});

test("the desktop is set in hutch.toml, and the rest of it stays", () => {
  assert.equal(withDesktop("", true), "version = 1\ndesktop = true\n");
  assert.equal(withDesktop("version = 1 # v\n", true), "version = 1 # v\ndesktop = true\n");
  assert.equal(withDesktop("version = 1\ndesktop = true # for QA\nbase = 'x'\n", false), "version = 1\ndesktop = false # for QA\nbase = 'x'\n");
  assert.equal(withDesktop("version = 1\n\n[size]\ncpu = 2\n", true), "version = 1\ndesktop = true\n\n[size]\ncpu = 2\n");
  assert.equal(withDesktop("[size]\ncpu = 2\n", true), "version = 1\ndesktop = true\n[size]\ncpu = 2\n");
});

test("slugs", () => {
  assert.equal(slugify("My App!"), "my-app");
  assert.equal(slugify("_My_app.v2.JS-"), "my-app-v2-js");
  assert.equal(slugify("a -- b"), "a-b");
  assert.equal(slugify("a".repeat(50)), "a".repeat(40));
  assert.equal(slugify(`${"a".repeat(39)}.bc`), "a".repeat(39));
  assert.equal(freeSlug("hutch", ["hutch", "hutch-2"]), "hutch-3");
});

test("create body tidies repositories and drops empty recipe files", () => {
  assert.deepEqual(
    createEnvironmentBody({
      repos: [{ repo: " github.com/a/b ", path: "", ref: " " }],
      recipe: { "on-create.sh": "npm i\n", Dockerfile: "  " },
    }),
    { repos: [{ repo: "github.com/a/b", path: "." }], recipe: { "on-create.sh": "npm i\n" } },
  );
  assert.deepEqual(createEnvironmentBody({ recipe: {} }), { repos: [] });
  assert.deepEqual(buildRefs({ ".": "", private: " dev " }), { ".": "remote", private: "dev" });
});

const repo = (account: string, name: string, can_push = true) => ({ account, id: `github.com/${name}`, full_name: name, can_push }) as GitHubRepo;

test("a list of repositories says whose it is, and how to use another account's", () => {
  assert.deepEqual(accountNote("ann", 2, "environment"), [
    "Repositories ann can see. All the environment's boxes use that account.",
    "To use another account's, make a separate environment or invite ann on GitHub.",
  ]);
  assert.match(accountNote("ann", 2, "box")[0] ?? "", /the account of this box's environment/);
  for (const from of ["environment", "box"] as const) assert.deepEqual(accountNote("ann", 1, from), ["Repositories ann can see."]);
  assert.deepEqual(accountNote("ann", 2), ["Repositories ann can see."]);
  assert.match(accountNote("", 2, "environment")[0] ?? "", /No account is set here/);
  assert.deepEqual(accountNote("", 0, "environment"), []);
});

test("adding a repository says what account the box gets", () => {
  assert.match(boxAccountNote("ann", ""), /gives the box that account, to clone/);
  assert.match(boxAccountNote("ann", "bob"), /gives the box that account, instead of bob/);
  assert.match(boxAccountNote("ann", "ann"), /The box uses that account/);
  assert.match(boxAccountNote("", "ann"), /only clone public.*takes ann from it/);
  assert.doesNotMatch(boxAccountNote("", ""), /takes/);
});

test("another account takes only what was picked from the first one's list", () => {
  const repos = [repo("ann", "ann/App")];
  assert.equal(pickedFrom("github.com/ann/App", repos, "ann"), true);
  assert.equal(pickedFrom("https://github.com/ann/App", repos, "ann"), false);
  assert.equal(pickedFrom("github.com/ann/App", repos, "bob"), false);
});

test("read only is said of what the account is known not to push to", () => {
  const repos = [repo("ann", "lib/Code", false), repo("ann", "ann/app"), repo("bob", "bob/own", false)];
  assert.equal(readOnly("https://github.com/LIB/code.git", repos, "ann"), true);
  for (const r of ["github.com/ann/app", "github.com/bob/own", "github.com/elsewhere/repo", ""]) assert.equal(readOnly(r, repos, "ann"), false, r);
});

test("an account that can't do everything says with which repositories", () => {
  const account = (access: "push" | "read" | "none" | "unknown") => ({ login: "bob", access, repos: ["ann/app", "ann/web"] });
  assert.equal(accessNote(account("none")), "Can't see ann/app, ann/web");
  assert.equal(accessNote(account("read"), "bob"), "bob can't push to ann/app, ann/web");
  assert.equal(accessNote(account("push")), undefined);
  assert.equal(accessNote(account("unknown")), undefined);
});
