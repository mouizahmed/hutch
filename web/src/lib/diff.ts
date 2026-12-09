// Unified diff parsing and word-level comparison for the Git page's viewer.

export type LineKind = "ctx" | "add" | "del" | "note";

export interface DiffLine {
  kind: LineKind;
  text: string;
  oldNo?: number;
  newNo?: number;
  /** Character ranges that changed within the line, from the word diff. */
  changed?: Array<[number, number]>;
}

export interface DiffHunk {
  header: string;
  lines: DiffLine[];
}

export interface DiffFile {
  oldPath: string;
  newPath: string;
  status: "modified" | "added" | "deleted" | "renamed";
  binary: boolean;
  hunks: DiffHunk[];
  added: number;
  removed: number;
}

export interface ParsedDiff {
  /** Anything before the first file, such as git show's --stat summary. */
  preamble: string;
  files: DiffFile[];
}

/** Undo git's C-style quoting of a path ("a/with \"quotes\""). */
function unquote(p: string): string {
  if (!p.startsWith('"') || !p.endsWith('"')) return p;
  const body = p.slice(1, -1);
  const bytes: number[] = [];
  const enc = new TextEncoder();
  for (let i = 0; i < body.length; i++) {
    const c = body[i];
    if (c !== "\\") {
      bytes.push(...enc.encode(c));
      continue;
    }
    const n = body[++i] ?? "";
    if (/[0-7]/.test(n)) {
      bytes.push(parseInt(body.slice(i, i + 3), 8));
      i += 2;
    } else {
      bytes.push(({ n: 10, t: 9, r: 13, '"': 34, "\\": 92 } as Record<string, number>)[n] ?? n.charCodeAt(0));
    }
  }
  return new TextDecoder().decode(new Uint8Array(bytes));
}

function stripPrefix(p: string): string {
  const u = unquote(p.trim());
  return u === "/dev/null" ? "" : u.replace(/^[ab]\//, "");
}

export function parseDiff(text: string): ParsedDiff {
  const lines = text.split("\n");
  const files: DiffFile[] = [];
  const pre: string[] = [];
  let file: DiffFile | null = null;
  let hunk: DiffHunk | null = null;
  let oldNo = 0;
  let newNo = 0;

  for (const line of lines) {
    if (line.startsWith("diff --git ")) {
      // "diff --git a/x b/x": the --- and +++ lines refine the paths below.
      const rest = line.slice("diff --git ".length);
      const m = /^(".*?"|\S+) (".*"|\S+)$/.exec(rest);
      const a = m?.[1] === undefined ? rest : stripPrefix(m[1]);
      const b = m?.[2] === undefined ? rest : stripPrefix(m[2]);
      file = { oldPath: a, newPath: b, status: "modified", binary: false, hunks: [], added: 0, removed: 0 };
      files.push(file);
      hunk = null;
      continue;
    }
    if (!file) {
      pre.push(line);
      continue;
    }
    if (!hunk) {
      if (line.startsWith("new file mode")) file.status = "added";
      else if (line.startsWith("deleted file mode")) file.status = "deleted";
      else if (line.startsWith("rename from ")) {
        file.status = "renamed";
        file.oldPath = unquote(line.slice("rename from ".length));
      } else if (line.startsWith("rename to ")) file.newPath = unquote(line.slice("rename to ".length));
      else if (line.startsWith("--- ")) {
        const p = stripPrefix(line.slice(4));
        if (p) file.oldPath = p;
        else file.status = "added";
      } else if (line.startsWith("+++ ")) {
        const p = stripPrefix(line.slice(4));
        if (p) file.newPath = p;
        else file.status = "deleted";
      } else if (line.startsWith("Binary files ") || line === "GIT binary patch") file.binary = true;
    }
    const h = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(line);
    if (h) {
      hunk = { header: line, lines: [] };
      file.hunks.push(hunk);
      oldNo = Number(h[1]);
      newNo = Number(h[2]);
      continue;
    }
    if (!hunk) continue;
    if (line.startsWith("+")) {
      hunk.lines.push({ kind: "add", text: line.slice(1), newNo: newNo++ });
      file.added++;
    } else if (line.startsWith("-")) {
      hunk.lines.push({ kind: "del", text: line.slice(1), oldNo: oldNo++ });
      file.removed++;
    } else if (line.startsWith(" ")) {
      hunk.lines.push({ kind: "ctx", text: line.slice(1), oldNo: oldNo++, newNo: newNo++ });
    } else if (line.startsWith("\\")) {
      hunk.lines.push({ kind: "note", text: line.slice(2) });
    }
  }
  // A trailing empty line from the final newline isn't content.
  while (pre.length && pre[pre.length - 1] === "") pre.pop();
  for (const f of files) for (const hk of f.hunks) markWordChanges(hk.lines);
  return { preamble: pre.join("\n"), files };
}

const TOKEN = /\w+|\s+|[^\w\s]/g;

/** Tokens' changed character ranges in a and b, by longest common subsequence. */
export function wordDiff(a: string, b: string): [Array<[number, number]>, Array<[number, number]>] | null {
  const ta = a.match(TOKEN) ?? [];
  const tb = b.match(TOKEN) ?? [];
  if (ta.length * tb.length > 40000) return null;
  const n = ta.length;
  const m = tb.length;
  // dp[i][j], flattened: the LCS length of ta[i:] and tb[j:].
  const w = m + 1;
  const dp = new Uint16Array((n + 1) * w);
  const at = (i: number, j: number) => dp[i * w + j] ?? 0;
  for (let i = n - 1; i >= 0; i--) {
    for (let j = m - 1; j >= 0; j--) {
      dp[i * w + j] = ta[i] === tb[j] ? at(i + 1, j + 1) + 1 : Math.max(at(i + 1, j), at(i, j + 1));
    }
  }
  const ra: Array<[number, number]> = [];
  const rb: Array<[number, number]> = [];
  const push = (r: Array<[number, number]>, s: number, e: number) => {
    const last = r.at(-1);
    if (last && last[1] === s) last[1] = e;
    else r.push([s, e]);
  };
  let i = 0;
  let j = 0;
  let pa = 0;
  let pb = 0;
  while (i < n || j < m) {
    const a = ta[i] ?? "";
    const b = tb[j] ?? "";
    if (i < n && j < m && a === b) {
      pa += a.length;
      pb += b.length;
      i++;
      j++;
    } else if (j < m && (i >= n || at(i, j + 1) >= at(i + 1, j))) {
      push(rb, pb, pb + b.length);
      pb += b.length;
      j++;
    } else {
      push(ra, pa, pa + a.length);
      pa += a.length;
      i++;
    }
  }
  return [ra, rb];
}

/**
 * Pair each run of removed lines with the added lines after it, line by line,
 * and mark what changed inside each pair. Lines that are wholly new or wholly
 * gone get no marks: the line colour already says so.
 */
function markWordChanges(lines: DiffLine[]) {
  let i = 0;
  while (i < lines.length) {
    if (lines[i]?.kind !== "del") {
      i++;
      continue;
    }
    const dels: DiffLine[] = [];
    for (let l = lines[i]; l?.kind === "del"; l = lines[++i]) dels.push(l);
    const adds: DiffLine[] = [];
    for (let l = lines[i]; l?.kind === "add"; l = lines[++i]) adds.push(l);
    dels.forEach((del, k) => {
      const add = adds[k];
      const d = add && wordDiff(del.text, add.text);
      if (!add || !d) return;
      // A line that changed almost entirely reads better without marks.
      const share = (r: Array<[number, number]>, len: number) => r.reduce((s, [a, b]) => s + b - a, 0) / Math.max(1, len);
      if (share(d[0], del.text.length) > 0.7 && share(d[1], add.text.length) > 0.7) return;
      del.changed = d[0];
      add.changed = d[1];
    });
  }
}

export interface SplitRowData {
  left: DiffLine | undefined;
  right: DiffLine | undefined;
  /** The lines' indexes in the hunk, for picking them. */
  leftIndex: number | undefined;
  rightIndex: number | undefined;
}

/** Rows for the side-by-side view: removed lines beside the added lines that replace them. */
export function splitRows(lines: DiffLine[]): SplitRowData[] {
  const rows: SplitRowData[] = [];
  let i = 0;
  for (let l = lines[i]; l; l = lines[i]) {
    if (l.kind === "ctx" || l.kind === "note") {
      rows.push({ left: l, right: l, leftIndex: i, rightIndex: i });
      i++;
      continue;
    }
    const dels: number[] = [];
    while (lines[i]?.kind === "del") dels.push(i++);
    const adds: number[] = [];
    while (lines[i]?.kind === "add") adds.push(i++);
    for (let k = 0; k < Math.max(dels.length, adds.length); k++) {
      const li = dels[k];
      const ri = adds[k];
      rows.push({ left: li === undefined ? undefined : lines[li], right: ri === undefined ? undefined : lines[ri], leftIndex: li, rightIndex: ri });
    }
  }
  return rows;
}

/** A path as git writes it in a patch header, C-quoted when it needs to be. */
export function quotePath(p: string): string {
  if (!/["\\\x00-\x1f\x7f]/.test(p)) return p;
  const esc = p.replace(/[\\"\x00-\x1f\x7f]/g, (c) => {
    const named: Record<string, string> = { "\\": "\\\\", '"': '\\"', "\n": "\\n", "\t": "\\t", "\r": "\\r" };
    return named[c] ?? `\\${c.charCodeAt(0).toString(8).padStart(3, "0")}`;
  });
  return `"${esc}"`;
}

/**
 * A patch for part of a hunk, to stage (forward) or to unstage or discard
 * (reverse, applied with git apply -R). selected holds indexes into the hunk's
 * lines; null takes the whole hunk.
 *
 * Forward, an unpicked removal stays as context and an unpicked addition is
 * left out. Reversed it's the other way round: the target already has the
 * unpicked additions (context) and lacks the unpicked removals (left out).
 * Returns null when nothing would change.
 */
export function buildPatch(file: DiffFile, hunk: DiffHunk, selected: Set<number> | null, reverse: boolean): string | null {
  const out: string[] = [];
  let changes = 0;
  let oldCount = 0;
  let newCount = 0;
  let lastKept = false;
  hunk.lines.forEach((l, i) => {
    const picked = selected === null || selected.has(i);
    let emit: string | null = null;
    if (l.kind === "ctx") emit = " ";
    else if (l.kind === "add") emit = picked ? "+" : reverse ? " " : null;
    else if (l.kind === "del") emit = picked ? "-" : reverse ? null : " ";
    else {
      // The only remaining kind is "note".
      if (lastKept) out.push(`\\ ${l.text}`);
      return;
    }
    lastKept = emit !== null;
    if (emit === null) return;
    if (emit !== " ") changes++;
    if (emit !== "+") oldCount++;
    if (emit !== "-") newCount++;
    out.push(emit + l.text);
  });
  if (changes === 0) return null;
  const m = /^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@(.*)$/.exec(hunk.header);
  const oldStart = m ? Number(m[1]) : 1;
  const newStart = m ? Number(m[2]) : 1;
  const a = quotePath(`a/${file.oldPath}`);
  const b = quotePath(`b/${file.newPath}`);
  return [
    `diff --git ${a} ${b}`,
    `--- ${a}`,
    `+++ ${b}`,
    `@@ -${oldStart},${oldCount} +${newStart},${newCount} @@${m?.[3] ?? ""}`,
    ...out,
    "",
  ].join("\n");
}
