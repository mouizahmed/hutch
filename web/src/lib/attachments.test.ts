import assert from "node:assert/strict";
import { test } from "node:test";
import { attachmentsBlock, fileName, newAttachment, pastesText } from "./attachments.ts";

test("two files of one name don't collide, and no name leaves its folder", () => {
  const [a, b] = [newAttachment("image.png"), newAttachment("image.png")];
  assert.notEqual(a.path, b.path);
  for (const [name, file] of [["my shot.png", "my shot.png"], ["../../.bashrc", ".._.._.bashrc"], ["a\\b\nc", "a_b_c"], ["..", "file"], ["", "file"]] as const) {
    const at = newAttachment(name);
    assert.equal(at.path, `/home/dev/.hutch/attachments/${at.id}/${file}`);
    assert.equal(fileName(at.path), file);
  }
});

test("a pasted screenshot or file is attached, and text stays text", () => {
  assert.equal(pastesText(["text/plain"]), true);
  assert.equal(pastesText(["text/plain", "text/html", "Files"]), true);
  assert.equal(pastesText(["Files"]), false);
  assert.equal(pastesText(["text/html", "Files"]), false);
  assert.equal(pastesText(["text/plain", "Files"]), false);
});

test("a prompt waits for its uploads and for a failed one to go", () => {
  const at = (state: "uploading" | "ready" | "failed") => ({ ...newAttachment("a"), state });
  assert.equal(attachmentsBlock([]), "");
  assert.equal(attachmentsBlock([at("ready")]), "");
  assert.match(attachmentsBlock([at("ready"), at("uploading")]), /Uploading/);
  assert.match(attachmentsBlock([at("uploading"), at("failed")]), /Remove it/);
});
