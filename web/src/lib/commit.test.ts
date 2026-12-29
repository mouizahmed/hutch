import assert from "node:assert/strict";
import { test } from "node:test";
import { joinMessage, splitMessage } from "./commit.ts";

test("a message is its summary, a blank line and its description", () => {
  assert.equal(joinMessage(" Fix it ", ""), "Fix it");
  assert.equal(joinMessage("Fix it", "Why.\n\n- one\n- two\n"), "Fix it\n\nWhy.\n\n- one\n- two");
});

test("amending starts from the whole message", () => {
  for (const message of ["Fix it", "Fix it\n\nWhy.\n\n- one\n- two"]) {
    const { summary, description } = splitMessage(`${message}\n`);
    assert.equal(summary, "Fix it");
    assert.equal(joinMessage(summary, description), message);
  }
});
