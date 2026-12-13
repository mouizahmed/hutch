// Helpers for reading and updating keys.identity_hosts inside user.toml
// without disturbing unrelated keys, tables, or comments.

export function normalizeIdentityHost(raw: string): { host?: string; error?: string } {
  let host = raw.trim().toLowerCase();
  if (host.endsWith(".")) host = host.slice(0, -1);
  if (!host) return { error: "Enter a hostname, e.g. service.example.com" };
  if (host.includes("://") || /[/*:\s]/.test(host) || host.startsWith(".") || host.includes("..")) {
    return { error: `Invalid HTTPS host "${raw.trim()}": use an exact hostname like service.example.com` };
  }
  return { host };
}

interface HostSpan {
  startLine: number;
  endLine: number;
  prefix: string; // everything up to and including "= "
  suffix: string; // trailing comment/whitespace after closing "]"
  rawValue: string;
}

function stripComment(line: string): string {
  let quote: '"' | "'" | null = null;
  for (let i = 0; i < line.length; i++) {
    const ch = line[i];
    if (quote === '"') {
      if (ch === "\\") {
        i++;
      } else if (ch === '"') {
        quote = null;
      }
    } else if (quote === "'") {
      if (ch === "'") quote = null;
    } else {
      if (ch === '"' || ch === "'") quote = ch;
      else if (ch === "#") return line.slice(0, i);
    }
  }
  return line;
}

function arrayBracketBalance(text: string): { closed: boolean; closeIdx: number } {
  let depth = 0;
  let quote: '"' | "'" | null = null;
  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (quote === '"') {
      if (ch === "\\") {
        i++;
      } else if (ch === '"') {
        quote = null;
      }
    } else if (quote === "'") {
      if (ch === "'") quote = null;
    } else {
      if (ch === '"' || ch === "'") quote = ch;
      else if (ch === "#") {
        const nl = text.indexOf("\n", i);
        if (nl === -1) break;
        i = nl;
      } else if (ch === "[") depth++;
      else if (ch === "]") {
        depth--;
        if (depth === 0) return { closed: true, closeIdx: i };
      }
    }
  }
  return { closed: false, closeIdx: -1 };
}

function findIdentityHostsSpan(lines: string[]): { span: HostSpan | null; keysHeaderLine: number; keysLastContentLine: number } {
  let currentTable = "";
  let keysHeaderLine = -1;
  let keysLastContentLine = -1;

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i] ?? "";
    const code = stripComment(line).trim();
    if (!code) continue;

    const tableMatch = code.match(/^\[([^\[\]]+)\]$/);
    if (tableMatch) {
      currentTable = (tableMatch[1] ?? "").trim();
      if (currentTable === "keys") {
        keysHeaderLine = i;
        keysLastContentLine = i;
      }
      continue;
    }

    if (currentTable === "keys") {
      keysLastContentLine = i;
    }

    const eqIdx = code.indexOf("=");
    if (eqIdx === -1) continue;
    const key = code.slice(0, eqIdx).trim();
    const isTarget =
      (currentTable === "" && key === "keys.identity_hosts") ||
      (currentTable === "keys" && key === "identity_hosts");
    if (!isTarget) continue;

    const rawEqIdx = line.indexOf("=");
    const afterEqStart = rawEqIdx + 1;
    const prefix = line.slice(0, afterEqIdxWithSpace(line, afterEqStart));
    let combined = line.slice(afterEqStart);
    let endLine = i;

    const firstCode = stripComment(combined).trim();
    if (firstCode.startsWith("[")) {
      let bal = arrayBracketBalance(combined);
      while (!bal.closed && endLine + 1 < lines.length) {
        endLine++;
        combined += "\n" + (lines[endLine] ?? "");
        bal = arrayBracketBalance(combined);
      }
      const closeIdx = bal.closed ? bal.closeIdx : combined.length - 1;
      const rawValue = combined.slice(0, closeIdx + 1).trim();
      const suffix = combined.slice(closeIdx + 1);
      return {
        span: { startLine: i, endLine, prefix, suffix, rawValue },
        keysHeaderLine,
        keysLastContentLine,
      };
    }

    return {
      span: { startLine: i, endLine: i, prefix, suffix: "", rawValue: firstCode },
      keysHeaderLine,
      keysLastContentLine,
    };
  }

  return { span: null, keysHeaderLine, keysLastContentLine };
}

function afterEqIdxWithSpace(line: string, afterEq: number): number {
  let idx = afterEq;
  while (idx < line.length && (line[idx] === " " || line[idx] === "\t")) idx++;
  return idx;
}

function parseTomlStringArray(raw: string): string[] {
  const out: string[] = [];
  let i = 0;
  while (i < raw.length) {
    const ch = raw[i];
    if (ch === "#") {
      const nl = raw.indexOf("\n", i);
      if (nl === -1) break;
      i = nl + 1;
      continue;
    }
    if (ch === '"') {
      let val = "";
      i++;
      while (i < raw.length && raw[i] !== '"') {
        if (raw[i] === "\\" && i + 1 < raw.length) {
          i++;
          const esc = raw[i] ?? "";
          val += esc === "n" ? "\n" : esc === "t" ? "\t" : esc;
        } else {
          val += raw[i] ?? "";
        }
        i++;
      }
      out.push(val);
    } else if (ch === "'") {
      const end = raw.indexOf("'", i + 1);
      if (end === -1) break;
      out.push(raw.slice(i + 1, end));
      i = end;
    }
    i++;
  }
  return out;
}

export function parseIdentityHosts(toml: string): string[] {
  const lines = toml.split(/\r?\n/);
  const { span } = findIdentityHostsSpan(lines);
  if (!span) return [];
  return parseTomlStringArray(span.rawValue);
}

export function setIdentityHosts(toml: string, hosts: string[]): string {
  const literal = "[" + hosts.map((h) => JSON.stringify(h)).join(", ") + "]";
  const normalized = toml.replace(/\r\n/g, "\n");
  const hadTrailingNewline = normalized.endsWith("\n");
  const lines = normalized === "" ? [] : (hadTrailingNewline ? normalized.slice(0, -1) : normalized).split("\n");
  const { span, keysHeaderLine, keysLastContentLine } = findIdentityHostsSpan(lines);

  if (span) {
    const replacement = span.prefix + literal + span.suffix;
    lines.splice(span.startLine, span.endLine - span.startLine + 1, replacement);
  } else if (keysHeaderLine >= 0) {
    lines.splice(keysLastContentLine + 1, 0, `identity_hosts = ${literal}`);
  } else {
    if (lines.length > 0 && (lines[lines.length - 1] ?? "").trim() !== "") {
      lines.push("");
    }
    lines.push("[keys]", `identity_hosts = ${literal}`);
  }

  return lines.join("\n") + "\n";
}
