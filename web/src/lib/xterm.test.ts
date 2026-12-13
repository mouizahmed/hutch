import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { test } from "node:test";
import { pathToFileURL } from "node:url";
import type { Terminal as TerminalType } from "@xterm/xterm";

interface XtermModule {
  Terminal?: typeof TerminalType;
  default?: XtermModule;
  x?: XtermModule;
}

function findTerminalExport(mod: XtermModule): typeof TerminalType | undefined {
  return mod.Terminal ?? mod.default?.Terminal ?? mod.x?.Terminal ?? mod.x?.default?.Terminal;
}

test("built xterm bundle handles DECRQM without ReferenceError", async () => {
  const assetsDir = path.resolve(import.meta.dirname, "../../../internal/webui/dist/assets");
  const xtermFiles = fs
    .readdirSync(assetsDir)
    .filter((name) => /^xterm-.*\.js$/.test(name))
    .sort();
  assert.ok(xtermFiles.length > 0, "expected built xterm-*.js chunk in internal/webui/dist/assets");

  for (const file of xtermFiles) {
    const source = fs.readFileSync(path.join(assetsDir, file), "utf8");
    assert.equal(
      /\(void 0\|\|\([a-zA-Z_$][\w$]*=\{\}\)\)/.test(source),
      false,
      `${file} contains Rollup-mangled undeclared enum IIFE`,
    );
  }

  const g = globalThis as Record<string, unknown>;
  const hadSelf = "self" in g;
  const hadWindow = "window" in g;
  const prevSelf = g.self;
  const prevWindow = g.window;
  g.self = globalThis;
  g.window = globalThis;

  try {
    let TerminalCtor: typeof TerminalType | undefined;
    for (const file of xtermFiles) {
      const mod = (await import(pathToFileURL(path.join(assetsDir, file)).href)) as XtermModule;
      TerminalCtor = findTerminalExport(mod);
      if (TerminalCtor) break;
    }
    assert.ok(TerminalCtor, "expected Terminal export in built xterm-*.js chunks");

    const term = new TerminalCtor({ allowProposedApi: true });
    const replies: string[] = [];
    term.onData((data) => replies.push(data));

    await new Promise<void>((resolve) => {
      term.write("\x1b[?2026$p\x1b[?2027$pDECRQM_OK\r\n", resolve);
    });

    assert.deepEqual(replies, ["\x1b[?2026;2$y", "\x1b[?2027;0$y"]);
    assert.equal(term.buffer.active.getLine(0)?.translateToString(true), "DECRQM_OK");
    term.dispose();
  } finally {
    if (hadSelf) g.self = prevSelf;
    else delete g.self;
    if (hadWindow) g.window = prevWindow;
    else delete g.window;
  }
});
