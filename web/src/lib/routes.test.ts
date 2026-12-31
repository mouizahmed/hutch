import assert from "node:assert/strict";
import { test } from "node:test";
import { parseLocation, parseRoute, routeToPath, type Route } from "./routes.ts";

test("every route round-trips through its path", () => {
  const all: Route[] = [
    { page: "boxes" },
    { page: "box", id: "dev-1" },
    { page: "box", id: "a/b c?" },
    { page: "box", id: "dev-1", tab: "network" },
    { page: "git", id: "dev-1" },
    { page: "git", id: "dev-1", wt: "wt/feature x" },
    { page: "git", id: "dev-1", file: "src/app.ts" },
    { page: "files", id: "dev-1" },
    { page: "machines" },
    { page: "machines", tab: "doctor" },
    { page: "environments" },
    { page: "environment", id: "env_1" },
    { page: "environment", id: "env_1", tab: "setup" },
    { page: "snapshots" },
    { page: "access" },
    { page: "agents" },
    { page: "user-layer" },
    { page: "mcp-callback" },
    { page: "events" },
    { page: "webhooks" },
    { page: "config" },
  ];
  for (const r of all) {
    const path = routeToPath(r);
    assert.ok(path.startsWith("/"), path);
    assert.ok(!path.startsWith("#"), path);
    assert.deepEqual(parseRoute(path), r, path);
  }
});

test("old and unknown addresses open the nearest page", () => {
  assert.deepEqual(parseRoute("/boxes/dev-1/diff?wt=x"), { page: "git", id: "dev-1", wt: "x" });
  assert.deepEqual(parseRoute("/boxes/dev-1/nope"), { page: "box", id: "dev-1" });
  assert.deepEqual(parseRoute("/nope"), { page: "boxes" });
  assert.deepEqual(parseRoute(""), { page: "boxes" });
});

test("parseLocation reads clean paths, legacy hash bookmarks, and fragment login codes", () => {
  assert.deepEqual(parseLocation({ pathname: "/machines", search: "", hash: "" }), {
    route: { page: "machines" },
    fromHash: false,
  });
  assert.deepEqual(parseLocation({ pathname: "/boxes/dev-1/git", search: "?file=README.md", hash: "" }), {
    route: { page: "git", id: "dev-1", file: "README.md" },
    fromHash: false,
  });
  assert.deepEqual(parseLocation({ pathname: "/", search: "", hash: "#/machines" }), {
    route: { page: "machines" },
    fromHash: true,
  });
  assert.deepEqual(parseLocation({ pathname: "/", search: "", hash: "#/boxes/dev-1/git?file=README.md" }), {
    route: { page: "git", id: "dev-1", file: "README.md" },
    fromHash: true,
  });
  assert.deepEqual(parseLocation({ pathname: "/", search: "", hash: "#/login?code=wl_abc123" }), {
    route: { page: "boxes" },
    loginCode: "wl_abc123",
    fromHash: true,
  });
});
