import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { test } from "node:test";
import { b64urlToBytes, deviceName, isIOS, pushDeviceId, pushSupport, subscribeProblem, type PushEnv } from "./push.ts";

const ok: PushEnv = { secure: true, serviceWorker: true, pushManager: true, ios: false, standalone: false };

test("push needs a secure context, and on iOS the Home Screen app", () => {
  assert.equal(pushSupport(ok), "ok");
  assert.equal(pushSupport({ ...ok, secure: false }), "insecure");
  assert.equal(pushSupport({ ...ok, secure: false, ios: true }), "insecure");
  assert.equal(pushSupport({ ...ok, ios: true, pushManager: false }), "ios-install");
  assert.equal(pushSupport({ ...ok, ios: true, standalone: true }), "ok");
  assert.equal(pushSupport({ ...ok, pushManager: false }), "unsupported");
  assert.equal(pushSupport({ ...ok, serviceWorker: false }), "unsupported");
});

const iphone = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1";
const ipad = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Safari/605.1.15";
const pixel = "Mozilla/5.0 (Linux; Android 15; Pixel 9) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36";

test("devices are named from the user agent", () => {
  assert.equal(deviceName(iphone), "Safari on iPhone");
  assert.equal(deviceName(ipad, 5), "Safari on iPad");
  assert.equal(deviceName(ipad, 0), "Safari on Mac");
  assert.equal(deviceName(pixel), "Chrome on Android");
  assert.equal(deviceName("curl/8"), "Browser");
  assert.equal(isIOS(iphone, 5), true);
  assert.equal(isIOS(ipad, 5), true);
  assert.equal(isIOS(ipad, 0), false);
  assert.equal(isIOS(pixel, 5), false);
});

test("a push service that fails says what to do, in Brave which setting", () => {
  const abort = new DOMException("Registration failed - push service error", "AbortError");
  assert.match(String(subscribeProblem(abort, true)), /brave:\/\/settings\/privacy/);
  assert.match(String(subscribeProblem(abort, false)), /couldn't reach its push service/);
  const other = new Error("no");
  assert.equal(subscribeProblem(other, true), other);
});

test("the VAPID key decodes from base64url, with or without padding", () => {
  assert.deepEqual(Array.from(b64urlToBytes("-_8")), [0xfb, 0xff]);
  assert.deepEqual(Array.from(b64urlToBytes("-_8=")), [0xfb, 0xff]);
});

test("a device's ID is the one hutchd gives it", async () => {
  const endpoint = "https://fcm.googleapis.com/fcm/send/abc123";
  const want = "push_" + createHash("sha256").update(endpoint).digest("hex").slice(0, 16);
  assert.equal(await pushDeviceId(endpoint), want);
});
