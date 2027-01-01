import assert from "node:assert/strict";
import { test } from "node:test";
import { desktopNotice } from "./desktop.ts";

const origin = "https://hutch-lab.example.ts.net:7500";

test("a running box's desktop opens at once on a secure page", () => {
  assert.equal(desktopNotice("b", { secure: true, asleep: false, origin }), null);
});

test("a console on plain HTTP says the desktop needs HTTPS, and offers the address there is", () => {
  const notice = desktopNotice("b", { secure: false, asleep: false, origin });
  assert.match(notice?.title ?? "", /needs HTTPS/);
  assert.ok(notice?.body.includes(origin));
  assert.equal(notice?.action, "Open over HTTPS");
});

test("with no such address it says how to get one, and has nothing to open", () => {
  const notice = desktopNotice("b", { secure: false, asleep: true, refused: "join a tailnet" });
  assert.deepEqual(notice, { title: "The desktop needs HTTPS", body: "join a tailnet" });
});

test("a sleeping box is woken only when asked", () => {
  assert.equal(desktopNotice("b", { secure: true, asleep: true, origin })?.action, "Wake and open");
  assert.match(desktopNotice("b", { secure: false, asleep: true, origin })?.body ?? "", /b is asleep/);
});
