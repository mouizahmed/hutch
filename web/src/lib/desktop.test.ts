import assert from "node:assert/strict";
import { test } from "node:test";
import { desktopNotice, poll, whileSeen } from "./desktop.ts";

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
  assert.deepEqual(notice, { title: "The desktop needs HTTPS", body: "Join a tailnet" });
});

test("a sleeping box is woken only when asked", () => {
  assert.equal(desktopNotice("b", { secure: true, asleep: true, origin })?.action, "Wake and open");
  assert.match(desktopNotice("b", { secure: false, asleep: true, origin })?.body ?? "", /b is asleep/);
});

/** Lets what a timer or a request started run. */
const settle = () => new Promise((resolve) => setImmediate(resolve));

test("pictures are asked for one at a time, each a while after the last ended", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  let asked = 0;
  let answer = () => {};
  let signal: AbortSignal | undefined;
  const stop = poll((s) => {
    asked++;
    signal = s;
    return new Promise<void>((resolve) => (answer = resolve));
  }, 3000);
  t.mock.timers.tick(60_000);
  assert.equal(asked, 1, "a second request while the first runs");
  answer();
  await settle();
  t.mock.timers.tick(2999);
  assert.equal(asked, 1);
  t.mock.timers.tick(1);
  assert.equal(asked, 2);
  stop();
  assert.equal(signal?.aborted, true);
  answer();
  await settle();
  t.mock.timers.tick(60_000);
  assert.equal(asked, 2, "a request after it stopped");
});

test("a hidden page, and a picture out of view, ask for nothing", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  const page = Object.assign(new EventTarget(), { visibilityState: "visible" });
  let intersect: (isIntersecting: boolean) => void = () => {};
  const before = { document: globalThis.document, IntersectionObserver: globalThis.IntersectionObserver };
  t.after(() => Object.assign(globalThis, before));
  Object.assign(globalThis, {
    document: page,
    IntersectionObserver: class {
      constructor(seen: (entries: { isIntersecting: boolean }[]) => void) {
        intersect = (isIntersecting) => seen([{ isIntersecting }]);
      }
      observe() {}
      disconnect() {}
    },
  });
  const show = (state: string) => {
    page.visibilityState = state;
    page.dispatchEvent(new Event("visibilitychange"));
  };
  let asked = 0;
  const minute = async () => {
    const was = asked;
    for (let i = 0; i < 20; i++) {
      await settle();
      t.mock.timers.tick(3000);
    }
    return asked - was;
  };
  const end = whileSeen({} as Element, () => poll(() => Promise.resolve(asked++), 3000));
  assert.equal(await minute(), 0, "before it's in view");
  intersect(true);
  assert.equal(await minute(), 20);
  show("hidden");
  assert.equal(await minute(), 0, "while the page is hidden");
  show("visible");
  assert.equal(await minute(), 20);
  intersect(false);
  assert.equal(await minute(), 0, "out of view");
  intersect(true);
  end();
  await settle();
  assert.equal(await minute(), 0, "after the picture is gone");
});
