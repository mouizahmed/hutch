import assert from "node:assert/strict";
import test from "node:test";
import { normalizeIdentityHost, parseIdentityHosts, setIdentityHosts } from "./identityConfig.ts";

test("parseIdentityHosts handles empty, dotted, table, and multiline forms", () => {
  assert.deepEqual(parseIdentityHosts(""), []);
  assert.deepEqual(parseIdentityHosts('archive_after = "14d"\n'), []);
  assert.deepEqual(parseIdentityHosts('keys.identity_hosts = ["a.example.com", \'b.example.com\']\n'), [
    "a.example.com",
    "b.example.com",
  ]);
  assert.deepEqual(
    parseIdentityHosts(
      '[keys]\nidentity_renew = "1m"\nidentity_hosts = [\n  "one.example.com", # comment\n  "two.example.com",\n]\n',
    ),
    ["one.example.com", "two.example.com"],
  );
});

test("setIdentityHosts preserves unrelated keys and comments", () => {
  const initial = [
    "# User config",
    'archive_after = "14d"',
    "",
    "[keys]",
    'identity_renew = "1m"',
    "",
    "[grants.\"github.com/me/app\"]",
    'autonomy = "full"',
    "",
  ].join("\n");

  const added = setIdentityHosts(initial, ["service.example.com"]);
  assert.deepEqual(parseIdentityHosts(added), ["service.example.com"]);
  assert.match(added, /# User config/);
  assert.match(added, /archive_after = "14d"/);
  assert.match(added, /identity_renew = "1m"/);
  assert.match(added, /autonomy = "full"/);

  const updated = setIdentityHosts(added, ["service.example.com", "api.example.com"]);
  assert.deepEqual(parseIdentityHosts(updated), ["service.example.com", "api.example.com"]);
  assert.match(updated, /identity_renew = "1m"/);

  const cleared = setIdentityHosts(updated, []);
  assert.deepEqual(parseIdentityHosts(cleared), []);
  assert.match(cleared, /archive_after = "14d"/);
});

test("setIdentityHosts creates [keys] section when missing and replaces multiline arrays", () => {
  const created = setIdentityHosts('archive_after = "30d"\n', ["id.example.com"]);
  assert.equal(created, 'archive_after = "30d"\n\n[keys]\nidentity_hosts = ["id.example.com"]\n');

  const multi = 'archive_after = "7d"\n[keys]\nidentity_hosts = [\n  "a.example.com",\n  "b.example.com",\n] # keep\n';
  const replaced = setIdentityHosts(multi, ["b.example.com"]);
  assert.equal(replaced, 'archive_after = "7d"\n[keys]\nidentity_hosts = ["b.example.com"] # keep\n');
});

test("normalizeIdentityHost validates exact hostnames", () => {
  assert.deepEqual(normalizeIdentityHost(" Service.Example.com. "), { host: "service.example.com" });
  assert.ok(normalizeIdentityHost("").error);
  assert.ok(normalizeIdentityHost("https://service.example.com").error);
  assert.ok(normalizeIdentityHost("*.example.com").error);
  assert.ok(normalizeIdentityHost("service.example.com:8443").error);
});
