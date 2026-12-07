// Mirrors Go keys.NormalizeDomain so invalid entries are caught inline before hitting PATCH /network.
export function normalizeDomain(raw: string): { domain?: string; error?: string } {
  let s = raw.trim().toLowerCase();
  if (s.endsWith(".")) s = s.slice(0, -1);
  if (!s) return { error: "empty domain" };
  if (s === "*" || s === "*.") {
    return { error: `wildcard "${raw}" is not allowed in network.domains; use network.egress = "open" instead` };
  }
  const bare = s.startsWith("*.") ? s.slice(2) : s;
  if (!bare || /[/*:\s]/.test(bare)) {
    return { error: `invalid domain "${raw}"` };
  }
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(bare) || bare.includes(":")) {
    return { error: `network.domains expects DNS names, not IP "${raw}" (use network.allow for host:port)` };
  }
  if (bare.startsWith(".") || bare.includes("..")) {
    return { error: `invalid domain "${raw}"` };
  }
  return { domain: s };
}
