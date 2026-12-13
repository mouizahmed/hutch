import type { TailnetState, TailnetStatus } from "./api.ts";

/** States the panel keeps polling through, until the node runs or stops. */
export function tailnetSettling(state: TailnetState | undefined): boolean {
  return state === "starting" || state === "needs_login" || state === "needs_machine_auth";
}

/**
 * Whether this page was loaded over the lead's tailnet node: by its MagicDNS
 * name, its short name, or one of its tailnet addresses. Leaving the tailnet
 * from such a page cuts the page off.
 */
export function viaTailnet(hostname: string, st: TailnetStatus | null | undefined): boolean {
  if (!st || st.state === "off") return false;
  const host = hostname.toLowerCase().replace(/^\[|\]$/g, "").replace(/\.$/, "");
  if (!host) return false;
  const dns = (st.dns_name ?? "").toLowerCase();
  if (dns && (host === dns || host === dns.split(".")[0])) return true;
  return (st.ips ?? []).some((ip) => ip.toLowerCase() === host);
}
