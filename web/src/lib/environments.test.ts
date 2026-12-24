import assert from "node:assert/strict";
import { test } from "node:test";
import { cleanPath, createEnvironmentBody, buildRefs, freeSlug, normalizeRepo, remoteRepo, reposProblem, slugify } from "./environments.ts";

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
