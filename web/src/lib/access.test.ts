import assert from "node:assert/strict";
import { test } from "node:test";
import { letsIn, stillNotified, tailscaleAllowed } from "./access.ts";

test("signing out says how many devices still get notifications, when any do", () => {
  assert.equal(stillNotified(0), "");
  assert.match(stillNotified(1), /^1 device still gets /);
  assert.match(stillNotified(3), /^3 devices still get /);
});

test("the allowed Tailscale logins and tags come from the effective setting", () => {
  const setting = (value: unknown) => ({ key: "api.tailscale_allow", value, display: "", layer: "machine" });
  assert.deepEqual(tailscaleAllowed([setting(["a@example.com", "tag:ops"])]), ["a@example.com", "tag:ops"]);
  assert.deepEqual(tailscaleAllowed([setting(null)]), []);
  assert.deepEqual(tailscaleAllowed([]), []);
});

test("the entry that lets this browser in is its login, or a tagged device's tag", () => {
  assert.equal(letsIn("A@example.com", { login: "a@example.com", node: "laptop" }), true);
  assert.equal(letsIn("b@example.com", { login: "a@example.com", node: "laptop" }), false);
  assert.equal(letsIn("tag:ops", { node: "server", tags: ["tag:ops"] }), true);
  assert.equal(letsIn("a@example.com", undefined), false);
});
