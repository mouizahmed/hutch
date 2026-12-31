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
    ["Backblaze B2", "https://s3.eu-1.backblazeb2.com", "eu-1"],
    ["Hetzner Object Storage", "https://eu-1.your-objectstorage.com", "eu-1"],
    ["S3-compatible", "https://typed.example", "eu-1"],
  ]);
  assert.deepEqual(config("AWS S3"), { endpoint: "", region: "eu-1", name: "b", access_key: "a", secret_key: "s" });
});

test("a new passphrase must be long enough and typed the same twice", () => {
  assert.match(passphraseProblem("short", "short") ?? "", /at least 12/);
  assert.match(passphraseProblem("correct horse battery", "correct horse batterz") ?? "", /don't match/);
  assert.equal(passphraseProblem("correct horse battery", "correct horse battery"), undefined);
});
