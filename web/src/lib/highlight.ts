// A small line-at-a-time syntax highlighter for diffs: comments, strings,
// numbers, keywords and type-like names, for the languages boxes mostly hold.
// Each diff line is coloured on its own, so a block comment or string that
// spans lines is only coloured on the lines where it starts or ends.

export type TokenKind = "kw" | "str" | "num" | "com" | "type";

export interface Token {
  start: number;
  end: number;
  kind: TokenKind;
}

interface Lang {
  keywords: Set<string>;
  line?: string[];
  block?: [string, string];
  strings: string[];
  /** String openers that may run over several lines (and their closers). */
  multi?: string[];
  /** Strings whose backslashes are literal (Go's raw `...`). */
  raw?: string[];
  types?: boolean;
}

const words = (s: string) => new Set(s.split(/\s+/).filter(Boolean));

const C_LIKE = "if else for while do switch case default break continue return goto const static struct enum union typedef sizeof void int char long short unsigned signed float double bool true false null nullptr new delete class public private protected virtual override final this namespace using template typename try catch throw extern inline volatile";

const LANGS: Record<string, Lang> = {
  go: {
    keywords: words("break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var nil true false iota any error string int int64 int32 uint uint64 byte rune bool float64 float32 make new len cap append copy delete panic recover"),
    line: ["//"],
    block: ["/*", "*/"],
    strings: ['"', "`", "'"],
    multi: ["`"],
    raw: ["`"],
    types: true,
  },
  js: {
    keywords: words("abstract as async await break case catch class const continue debugger declare default delete do else enum export extends false finally for from function get if implements import in instanceof interface keyof let namespace new null of private protected public readonly return satisfies set static super switch this throw true try type typeof undefined var void while with yield"),
    line: ["//"],
    block: ["/*", "*/"],
    strings: ['"', "'", "`"],
    multi: ["`"],
    types: true,
  },
  py: {
    keywords: words("False None True and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield self match case"),
    line: ["#"],
    strings: ['"', "'"],
    multi: ['"""', "'''"],
    types: true,
  },
  rs: {
    keywords: words("as async await break const continue crate dyn else enum extern false fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait true type unsafe use where while Some None Ok Err"),
    line: ["//"],
    block: ["/*", "*/"],
    strings: ['"'],
    types: true,
  },
  c: { keywords: words(C_LIKE + " include define ifdef ifndef endif struct import package fun val var when object interface extends implements throws let func guard self Self"), line: ["//"], block: ["/*", "*/"], strings: ['"', "'"], types: true },
  sh: {
    keywords: words("if then else elif fi for while until do done case esac in function return exit local export readonly set unset shift break continue echo printf cd source trap eval exec"),
    line: ["#"],
    strings: ['"', "'"],
  },
  rb: { keywords: words("def end if elsif else unless while until for in do return class module self nil true false and or not begin rescue ensure yield require attr_accessor"), line: ["#"], strings: ['"', "'"], types: true },
  sql: { keywords: words("select from where insert into values update set delete create table alter drop index join left right inner outer on group by order having limit offset as and or not null is in exists primary key references default unique begin commit rollback SELECT FROM WHERE INSERT INTO VALUES UPDATE SET DELETE CREATE TABLE ALTER DROP INDEX JOIN LEFT RIGHT INNER OUTER ON GROUP BY ORDER HAVING LIMIT OFFSET AS AND OR NOT NULL IS IN EXISTS PRIMARY KEY REFERENCES DEFAULT UNIQUE"), line: ["--"], block: ["/*", "*/"], strings: ["'", '"'] },
  css: { keywords: words("important media import supports keyframes from to root"), block: ["/*", "*/"], strings: ['"', "'"] },
  data: { keywords: words("true false null yes no on off"), line: ["#"], strings: ['"', "'"] },
  json: { keywords: words("true false null"), strings: ['"'] },
  docker: { keywords: words("FROM RUN CMD ENTRYPOINT COPY ADD ENV ARG WORKDIR EXPOSE USER LABEL VOLUME AS HEALTHCHECK SHELL ONBUILD STOPSIGNAL"), line: ["#"], strings: ['"', "'"] },
};

const BY_EXT: Record<string, string> = {
  go: "go",
  js: "js", jsx: "js", mjs: "js", cjs: "js", ts: "js", tsx: "js", mts: "js", cts: "js", vue: "js", svelte: "js",
  py: "py", pyi: "py",
  rs: "rs",
  c: "c", h: "c", cc: "c", cpp: "c", hpp: "c", cxx: "c", java: "c", kt: "c", kts: "c", swift: "c", cs: "c", scala: "c", dart: "c", m: "c", zig: "c",
  sh: "sh", bash: "sh", zsh: "sh", fish: "sh",
  rb: "rb",
  sql: "sql",
  css: "css", scss: "css", less: "css",
  yml: "data", yaml: "data", toml: "data", ini: "data", conf: "data", env: "data",
  json: "json", jsonc: "json",
};

/** The highlighter for a path, or null for files it doesn't know (plain text). */
export function langFor(path: string): Lang | null {
  const base = path.split("/").pop() ?? path;
  if (/^(Dockerfile|Containerfile)(\..*)?$/.test(base)) return LANGS.docker ?? null;
  if (base === "Makefile" || base.endsWith(".mk")) return LANGS.sh ?? null;
  const ext = base.includes(".") ? (base.split(".").pop() ?? "").toLowerCase() : "";
  const key = BY_EXT[ext];
  return key ? (LANGS[key] ?? null) : null;
}

const IDENT = /[A-Za-z_$][\w$]*/y;
const NUMBER = /(?:0[xX][\da-fA-F_]+|0[bB][01_]+|\d[\d_]*(?:\.\d[\d_]*)?(?:[eE][+-]?\d+)?)\b/y;

export const TOKEN_CLASS: Record<TokenKind, string> = {
  kw: "text-[var(--syn-kw)]",
  str: "text-[var(--syn-str)]",
  num: "text-[var(--syn-num)]",
  com: "text-[var(--syn-com)] italic",
  type: "text-[var(--syn-type)]",
};

/** Where a line starts: inside a block comment, inside a multi-line string, or neither. */
export interface LineState {
  comment?: boolean;
  string?: string;
}

/**
 * Colour consecutive lines of one file, carrying block comments and
 * multi-line strings from line to line. start is the state before the first
 * line, when the lines are a slice of a file.
 */
export function highlightLines(lines: string[], lang: Lang | null, start: LineState = {}): Token[][] {
  if (!lang) return lines.map(() => []);
  let state: LineState = { ...start };
  return lines.map((text) => {
    const [tokens, next] = scanLine(text, lang, state);
    state = next;
    return tokens;
  });
}

/** Where a string opened by q (at i) ends, or -1 when it runs past the line. */
function stringEnd(text: string, i: number, q: string, raw: boolean): number {
  let j = i;
  while (j < text.length) {
    if (!raw && text[j] === "\\") {
      j += 2;
      continue;
    }
    if (text.startsWith(q, j)) return j + q.length;
    j++;
  }
  return -1;
}

function scanLine(text: string, lang: Lang, state: LineState): [Token[], LineState] {
  const out: Token[] = [];
  const n = text.length;
  let i = 0;
  if (n > 2000) return [[], state];
  if (state.comment && lang.block) {
    const close = text.indexOf(lang.block[1]);
    if (close < 0) return [n ? [{ start: 0, end: n, kind: "com" }] : [], state];
    out.push({ start: 0, end: close + lang.block[1].length, kind: "com" });
    i = close + lang.block[1].length;
  } else if (state.string) {
    const end = stringEnd(text, 0, state.string, !!lang.raw?.includes(state.string));
    if (end < 0) return [n ? [{ start: 0, end: n, kind: "str" }] : [], state];
    out.push({ start: 0, end, kind: "str" });
    i = end;
  }
  while (i < n) {
    const c = text.charAt(i);
    if (lang.line?.some((p) => text.startsWith(p, i))) {
      out.push({ start: i, end: n, kind: "com" });
      return [out, {}];
    }
    if (lang.block && text.startsWith(lang.block[0], i)) {
      const close = text.indexOf(lang.block[1], i + lang.block[0].length);
      if (close < 0) {
        out.push({ start: i, end: n, kind: "com" });
        return [out, { comment: true }];
      }
      out.push({ start: i, end: close + lang.block[1].length, kind: "com" });
      i = close + lang.block[1].length;
      continue;
    }
    const multi = lang.multi?.find((q) => text.startsWith(q, i));
    if (multi) {
      const end = stringEnd(text, i + multi.length, multi, !!lang.raw?.includes(multi));
      if (end < 0) {
        out.push({ start: i, end: n, kind: "str" });
        return [out, { string: multi }];
      }
      out.push({ start: i, end, kind: "str" });
      i = end;
      continue;
    }
    if (lang.strings.includes(c)) {
      let j = i + 1;
      while (j < n && text[j] !== c) j += text[j] === "\\" ? 2 : 1;
      const end = Math.min(n, j + 1);
      out.push({ start: i, end, kind: "str" });
      i = end;
      continue;
    }
    if (/\d/.test(c) && (i === 0 || !/[\w$]/.test(text.charAt(i - 1)))) {
      NUMBER.lastIndex = i;
      const m = NUMBER.exec(text);
      if (m) {
        out.push({ start: i, end: i + m[0].length, kind: "num" });
        i += m[0].length;
        continue;
      }
    }
    if (/[A-Za-z_$]/.test(c) && (i === 0 || !/[\w$]/.test(text.charAt(i - 1)))) {
      IDENT.lastIndex = i;
      const m = IDENT.exec(text);
      if (m) {
        const w = m[0];
        if (lang.keywords.has(w)) out.push({ start: i, end: i + w.length, kind: "kw" });
        else if (lang.types && /^[A-Z][a-z0-9]/.test(w)) out.push({ start: i, end: i + w.length, kind: "type" });
        i += w.length;
        continue;
      }
    }
    i++;
  }
  return [out, {}];
}

/** A guess at the state before a slice of a file starts, from its first line. */
export function guessState(first: string, lang: Lang | null): LineState {
  if (!lang?.block) return {};
  const t = first.trimStart();
  // " * text" or a line that closes a comment it didn't open.
  if (t.startsWith("* ") || t === "*" || (t.includes(lang.block[1]) && !t.includes(lang.block[0]))) return { comment: true };
  return {};
}
