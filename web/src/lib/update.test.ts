import assert from "node:assert/strict";
import { test } from "node:test";
import { assetsOf } from "./update.ts";

const page = (js: string, css: string) =>
  `<link rel="icon" href="/hutch-icon.svg" /><script type="module" crossorigin src="/assets/${js}"></script><link rel="stylesheet" crossorigin href="/assets/${css}">`;

test("a console with a new script or only new styles is another build", () => {
  const now = assetsOf(page("index-a.js", "index-a.css"));
  assert.equal(now, "/assets/index-a.css /assets/index-a.js");
  assert.equal(assetsOf(page("index-a.js", "index-a.css")), now);
  assert.notEqual(assetsOf(page("index-b.js", "index-a.css")), now);
  assert.notEqual(assetsOf(page("index-a.js", "index-b.css")), now);
});

test("a page without built files, as in development, has none", () => {
  assert.equal(assetsOf('<script type="module" src="/src/main.tsx"></script>'), "");
});
