// Conflict markers in a file, as text segments and conflict blocks, and the
// file put back together from a choice per block.

export interface TextSegment {
  kind: "text";
  lines: string[];
}

export interface ConflictBlock {
  kind: "conflict";
  ours: string[];
  base?: string[];
  theirs: string[];
  oursLabel: string;
  theirsLabel: string;
}

export type Segment = TextSegment | ConflictBlock;

export type Choice = { take: "ours" | "theirs" | "ours-theirs" | "theirs-ours" } | { take: "edit"; text: string };

/** Splits a file on git's conflict markers (diff3's ||||||| base included). Lines keep any \r. */
export function parseConflicts(content: string): Segment[] {
  const lines = content.split("\n");
  const out: Segment[] = [];
  let text: string[] = [];
  let block: ConflictBlock | null = null;
  // The block's lines as written, markers included, in case it never closes.
  let raw: string[] = [];
  let part: "ours" | "base" | "theirs" = "ours";
  const marker = (l: string, m: string) => l === m || l.startsWith(`${m} `) || l === `${m}\r` || l.startsWith(`${m}\t`);
  for (const l of lines) {
    if (!block && marker(l, "<<<<<<<")) {
      if (text.length) out.push({ kind: "text", lines: text });
      text = [];
      block = { kind: "conflict", ours: [], theirs: [], oursLabel: l.slice(8).trim(), theirsLabel: "" };
      raw = [l];
      part = "ours";
      continue;
    }
    if (block) {
      raw.push(l);
      if (part === "ours" && marker(l, "|||||||")) {
        block.base = [];
        part = "base";
        continue;
      }
      if (part !== "theirs" && marker(l, "=======")) {
        part = "theirs";
        continue;
      }
      if (part === "theirs" && marker(l, ">>>>>>>")) {
        block.theirsLabel = l.slice(8).trim();
        out.push(block);
        block = null;
        continue;
      }
      const target = part === "ours" ? block.ours : part === "base" ? block.base : block.theirs;
      if (!target) throw new Error("conflict block has no base section");
      target.push(l);
      continue;
    }
    text.push(l);
  }
  // An unterminated block isn't a conflict git wrote; keep it as text.
  if (block) {
    out.push({ kind: "text", lines: raw });
  } else if (text.length) {
    out.push({ kind: "text", lines: text });
  }
  return out;
}

export function resolved(block: ConflictBlock, c: Choice): string[] {
  switch (c.take) {
    case "ours":
      return block.ours;
    case "theirs":
      return block.theirs;
    case "ours-theirs":
      return [...block.ours, ...block.theirs];
    case "theirs-ours":
      return [...block.theirs, ...block.ours];
    case "edit":
      return c.text.split("\n");
  }
}

/** The file with each block replaced by its choice; null while any block is undecided. */
export function assemble(segments: Segment[], choices: Array<Choice | undefined>): string | null {
  const out: string[] = [];
  let b = 0;
  for (const s of segments) {
    if (s.kind === "text") {
      out.push(...s.lines);
      continue;
    }
    const c = choices[b++];
    if (!c) return null;
    out.push(...resolved(s, c));
  }
  return out.join("\n");
}
