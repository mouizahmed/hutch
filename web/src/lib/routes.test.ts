import assert from "node:assert/strict";
import { test } from "node:test";
import { parseRoute, routeToHash, type Route } from "./routes.ts";

test("every route round-trips through its address", () => {
  const all: Route[] = [
    { page: "boxes" },
    { page: "box", id: "dev-1" },
    { page: "box", id: "a/b c?" },
    { page: "git", id: "dev-1" },
    { page: "git", id: "dev-1", wt: "wt/feature x" },
    { page: "files", id: "dev-1" },
    { page: "snapshots" },
    { page: "machines" },
    { page: "projects" },
    { page: "project", id: "github.com/me/repo" },
    { page: "keys" },
    { page: "agents" },
    { page: "user-layer" },
    { page: "events" },
    { page: "config" },
  ];
  for (const r of all) {
    const hash = routeToHash(r);
    assert.ok(hash.startsWith("#/"), hash);
    assert.deepEqual(parseRoute(hash.slice(1)), r, hash);
  }
});

test("old and unknown addresses open the nearest page", () => {
  assert.deepEqual(parseRoute("/boxes/dev-1/diff?wt=x"), { page: "git", id: "dev-1", wt: "x" });
  assert.deepEqual(parseRoute("/boxes/dev-1/nope"), { page: "box", id: "dev-1" });
  assert.deepEqual(parseRoute("/nope"), { page: "boxes" });
  assert.deepEqual(parseRoute(""), { page: "boxes" });
});
