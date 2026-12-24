// An operation's output, split into the steps hutchd prints as "==> title" and
// the coloured text under each. Pure, so node can test it.

export interface LogChunk {
  text: string;
  /** When it arrived, unless it's output kept from before. */
  at?: number | undefined;
}

export interface LogStep {
  /** "" is what came before the first step. */
  title: string;
  body: string;
  at?: number | undefined;
}

export function logSteps(chunks: readonly LogChunk[]): LogStep[] {
  const text = chunks.map((c) => c.text).join("");
  // hutchd puts a line break before its headings, in one write with them.
  // Installers print "==> " too, but on the line after their last.
  const starts = new Set<number>();
  chunks.reduce((offset, c) => (starts.add(offset), offset + c.text.length), 0);
  const heads = [...text.matchAll(/^==> (.*)\r?\n?/gm)].filter(
    ({ index: i }) => i === 0 || text.slice(0, i).endsWith("\n\n") || starts.has(i - 1),
  );
  // The arrival of the chunk that offset is in. Offsets only grow.
  let i = 0;
  let end = chunks[0]?.text.length ?? 0;
  const arrival = (offset: number) => {
    while (offset >= end && i < chunks.length - 1) end += chunks[++i]?.text.length ?? 0;
    return chunks[i]?.at;
  };
  const steps = heads.map((h, n): LogStep => ({
    title: (h[1] ?? "").trim(),
    body: tidy(text.slice(h.index + h[0].length, heads[n + 1]?.index)),
    at: arrival(h.index),
  }));
  const before = tidy(text.slice(0, heads[0]?.index));
  return before ? [{ title: "", body: before }, ...steps] : steps;
}

/** Without blank lines around it, and with only the last state of a line redrawn in place. */
const tidy = (body: string) =>
  body
    .replace(/\r+\n/g, "\n")
    .replace(/[^\n]*\r(?=[^\n])/g, "")
    .replace(/^\s*\n|\s+$/g, "");

/** A terminal's 16 colours, in SGR order. */
export const ANSI_COLORS = [
  "black", "red", "green", "yellow", "blue", "magenta", "cyan", "white",
  "brightBlack", "brightRed", "brightGreen", "brightYellow", "brightBlue", "brightMagenta", "brightCyan", "brightWhite",
] as const;

export interface LogSpan {
  text: string;
  color?: (typeof ANSI_COLORS)[number] | undefined;
  bold?: boolean | undefined;
}

// Colour codes, and every other escape sequence, which means nothing in a log.
const ESCAPE = /\x1b(?:\[([0-9;]*)m|\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-_])/g;

/** Text as a terminal would colour it: the 16 colours and bold. */
export function logSpans(text: string): LogSpan[] {
  const spans: LogSpan[] = [];
  let style: Omit<LogSpan, "text"> = {};
  let from = 0;
  const push = (to: number) => {
    if (to > from) spans.push({ text: text.slice(from, to), ...style });
  };
  for (const m of text.matchAll(ESCAPE)) {
    push(m.index);
    from = m.index + m[0].length;
    if (m[1] !== undefined) style = restyle(style, m[1].split(";").map(Number));
  }
  push(text.length);
  return spans;
}

function restyle(style: Omit<LogSpan, "text">, codes: number[]): Omit<LogSpan, "text"> {
  let next = { ...style };
  for (let i = 0; i < codes.length; i++) {
    const c = codes[i] ?? 0;
    if (c === 0) next = {};
    else if (c === 1) next.bold = true;
    else if (c === 22) next.bold = undefined;
    else if (c === 39) next.color = undefined;
    else if (c >= 30 && c <= 37) next.color = ANSI_COLORS[c - 30];
    else if (c >= 90 && c <= 97) next.color = ANSI_COLORS[c - 82];
    else if (c === 38 || c === 48) {
      // 256 colours (5;n) or RGB (2;r;g;b): only the first 16 have a name here.
      if (c === 38) next.color = codes[i + 1] === 5 ? ANSI_COLORS[codes[i + 2] ?? -1] : undefined;
      i += codes[i + 1] === 5 ? 2 : 4;
    }
  }
  return next;
}

/** 42s, or 3m 05s. */
export function elapsed(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000));
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${String(s % 60).padStart(2, "0")}s`;
}
