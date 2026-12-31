import assert from "node:assert/strict";
import { test } from "node:test";
import { blockerRoute, bucketConfig, bucketProvider, bucketProviders, passphraseProblem, sentence, uploading } from "./bucket.ts";

const typed = { region: " eu-1 ", endpoint: " https://typed.example ", name: " b ", accessKey: " a ", secretKey: " s " };
const config = (name: string) => bucketConfig(bucketProvider(name), typed);

test("each provider sends the endpoint and region it takes", () => {
  const got = bucketProviders.map((p) => {
    const c = config(p.name);
    return [p.name, c.endpoint, c.region];
  });
  assert.deepEqual(got, [
    ["AWS S3", "", "eu-1"],
    ["Cloudflare R2", "https://typed.example", "auto"],
    ["S3-compatible", "https://typed.example", "eu-1"],
  ]);
  assert.deepEqual(config("AWS S3"), { endpoint: "", region: "eu-1", name: "b", access_key: "a", secret_key: "s" });
});

test("a provider the console doesn't name is only S3-compatible", () => {
  assert.equal(bucketProvider("Backblaze B2").keys, undefined);
});

test("a new passphrase must be long enough and typed the same twice", () => {
  assert.match(passphraseProblem("short", "short") ?? "", /at least 12/);
  assert.match(passphraseProblem("correct horse battery", "correct horse batterz") ?? "", /don't match/);
  assert.equal(passphraseProblem("correct horse battery", "correct horse battery"), undefined);
});

test("each thing in the way links to where it's dealt with", () => {
  const at = (kind: string, name: string) => blockerRoute({ kind, name, reason: "" }, ["b1"]);
  assert.deepEqual(at("machine", "far"), { page: "machines" });
  assert.deepEqual(at("box", "b1"), { page: "box", id: "b1" });
  assert.deepEqual(at("move", "b1"), { page: "box", id: "b1" });
  assert.deepEqual(at("pending", "b1"), { page: "box", id: "b1" });
  assert.equal(at("pending", "gone"), undefined);
  assert.deepEqual(at("snapshot", "s1"), { page: "snapshots" });
  assert.deepEqual(at("template_version", "web-app v12"), { page: "environment", id: "web-app" });
  for (const kind of ["join_token", "cleanup", "handover", "operation"]) assert.equal(at(kind, "x"), undefined);
});

test("the bucket is read again while anything is left to upload", () => {
  const count = (backed_up: number) => ({ total: 2, backed_up });
  const info = (boxes: number, keep_old = 0) => ({
    configured: true,
    healthy: true,
    object_lock: false,
    keep_old,
    backups: { boxes: count(boxes), snapshots: count(2), template_versions: count(2) },
  });
  assert.equal(uploading(info(1)), true);
  assert.equal(uploading(info(2)), false);
  assert.equal(uploading(info(2, 1)), true);
});

test("a server's error reads as a sentence", () => {
  assert.equal(sentence("nothing was changed."), "Nothing was changed.");
});
