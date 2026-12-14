import assert from "node:assert/strict";
import { test } from "node:test";
import type { TailnetStatus } from "./api.ts";
import { tailnetSettling, tailscaleName, viaTailnet } from "./tailnet.ts";

test("a Tailscale caller is named by login, or by node and tags when tagged", () => {
  assert.equal(tailscaleName({ login: "alice@example.com", node: "alice-laptop" }), "alice@example.com");
  assert.equal(tailscaleName({ node: "ci-runner", tags: ["tag:ops", "tag:ci"] }), "ci-runner (tag:ops, tag:ci)");
  assert.equal(tailscaleName({ node: "phone" }), "phone");
});

const running: TailnetStatus = {
  state: "running",
  hostname: "hutch-homelab",
  dns_name: "hutch-homelab.tail1234.ts.net",
  ips: ["100.101.102.103", "fd7a:115c:a1e0::1"],
  auth_key_stored: false,
};

test("a page on the node's MagicDNS name, short name or address is over the tailnet", () => {
  assert.equal(viaTailnet("hutch-homelab.tail1234.ts.net", running), true);
  assert.equal(viaTailnet("HUTCH-HOMELAB.tail1234.ts.net.", running), true);
  assert.equal(viaTailnet("hutch-homelab", running), true);
  assert.equal(viaTailnet("100.101.102.103", running), true);
  assert.equal(viaTailnet("[fd7a:115c:a1e0::1]", running), true);
});

test("a page on api.listen isn't over the tailnet", () => {
  assert.equal(viaTailnet("127.0.0.1", running), false);
  assert.equal(viaTailnet("homelab.example.com", running), false);
  assert.equal(viaTailnet("hutch-homelab.tail1234.ts.net", { state: "off", auth_key_stored: false }), false);
  assert.equal(viaTailnet("hutch-homelab.tail1234.ts.net", null), false);
});

test("the panel polls only while the node is joining", () => {
  assert.equal(tailnetSettling("starting"), true);
  assert.equal(tailnetSettling("needs_login"), true);
  assert.equal(tailnetSettling("needs_machine_auth"), true);
  assert.equal(tailnetSettling("running"), false);
  assert.equal(tailnetSettling("off"), false);
  assert.equal(tailnetSettling(undefined), false);
});
