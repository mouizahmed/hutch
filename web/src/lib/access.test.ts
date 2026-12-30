import assert from "node:assert/strict";
import { test } from "node:test";
import { stillNotified, tailscaleAllowed } from "./access.ts";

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
