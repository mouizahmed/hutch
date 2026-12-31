import assert from "node:assert/strict";
import { test } from "node:test";
import { bucketConfig, bucketProvider, bucketProviders, passphraseProblem } from "./bucket.ts";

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
