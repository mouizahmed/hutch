import assert from "node:assert/strict";
import { test } from "node:test";
import {
  cleanPath,
  commitSummary,
  createEnvironmentBody,
  environmentRepoURL,
  buildRefs,
  freeSlug,
  gitRepoPaths,
  gitURL,
  normalizeRepo,
  olderConfig,
  remoteRepo,
  reposProblem,
  setupExample,
  imageName,
  recipeFileURL,
  repoSummary,
  slugify,
  staleSummary,
} from "./environments.ts";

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

test("repository summary", () => {
  assert.equal(repoSummary([]), "no repository");
  assert.equal(repoSummary([{ repo: "github.com/a/b", path: "." }]), "a/b");
  assert.equal(
    repoSummary([{ repo: "github.com/a/b", path: "." }, { repo: "gitlab.com/a/c", path: "private" }]),
    "a/b, gitlab.com/a/c",
  );
});

test("slugs", () => {
  assert.equal(slugify("My App!"), "my-app");
  assert.equal(slugify("_My_app.v2.JS-"), "my-app-v2-js");
  assert.equal(slugify("a -- b"), "a-b");
  assert.equal(slugify("a".repeat(50)), "a".repeat(40));
  assert.equal(slugify(`${"a".repeat(39)}.bc`), "a".repeat(39));
  assert.equal(freeSlug("hutch", ["hutch", "hutch-2"]), "hutch-3");
});

test("drift", () => {
  assert.equal(staleSummary(["repos", "secrets"], 2), "Repos and secrets changed since v2.");
  assert.equal(olderConfig({ config_version: 1 }, { config_version: 2 }), true);
  assert.equal(olderConfig({}, { config_version: 2 }), false);
  assert.equal(commitSummary({ commits: { ".": "1234567890abcdef" } }), "1234567890ab");
  assert.equal(commitSummary({ commits: { ".": "1234567890", private: "abcdef0123" } }), "1234567, private abcdef0");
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
  assert.equal(imageName("ghcr.io/me/hutch-default@sha256:ab"), "hutch-default");
  assert.equal(imageName(undefined), "default");
});

test("request URLs", () => {
  assert.equal(recipeFileURL("e 1", "on-create.sh"), "/v1/environments/e%201/recipe/file?path=on-create.sh");
  assert.equal(recipeFileURL("e1", "conf/x", 3), "/v1/environments/e1/recipe/file?path=conf%2Fx&revision=3");
  assert.equal(environmentRepoURL("e1", "."), "/v1/environments/e1/repos?path=.");
  assert.equal(gitURL("box", "status"), "/v1/boxes/box/git/status");
  assert.equal(
    gitURL({ box: "box", wt: "w", repo: "private" }, "log", { skip: "0" }),
    "/v1/boxes/box/git/log?skip=0&wt=w&repo=private",
  );
});

test("git repository choices", () => {
  assert.deepEqual(gitRepoPaths([".", "private"], undefined), [".", "private"]);
  assert.deepEqual(gitRepoPaths(undefined, { repos: [{ repo: "github.com/a/b", path: "web" }] }), ["web"]);
});

test("setup example enters each repository", () => {
  assert.equal(setupExample([]), "npm install");
  assert.equal(setupExample(["."]), "npm install");
  assert.equal(setupExample([".", "private"]), "npm install\n(cd private && npm install)");
});
