import { useEffect, useState } from "react";
import {
  PixelCheck as Check,
  PixelClose as X,
  PixelGlobe as Globe,
  PixelList as List,
  PixelLock as Lock,
  PixelShield as Shield,
  PixelSliders as SlidersHorizontal,
} from "./PixelIcons";
import { api, type Box, type BoxNetwork } from "../lib/api";
import { normalizeDomain } from "../lib/domain";

interface NetworkCardProps {
  box: Box;
  onNotify: (msg: string) => void;
  onUpdated: () => void;
}

export function NetworkCard({ box, onNotify, onUpdated }: NetworkCardProps) {
  const [net, setNet] = useState<BoxNetwork | null>(null);
  const [egress, setEgress] = useState<"open" | "deny" | "allowlist">("open");
  const [domains, setDomains] = useState<string[]>([]);
  const [inbound, setInbound] = useState<"proxy" | "locked">("proxy");
  const [domainInput, setDomainInput] = useState("");
  const [domainErr, setDomainErr] = useState<string | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    let cancelled = false;
    void api
      .getNetwork(box.id)
      .then((res) => {
        if (cancelled) return;
        setNet(res);
        setEgress(res.egress || "open");
        setDomains(res.domains ?? []);
        setInbound(res.inbound || "proxy");
      })
      .catch(() => {
        // Fallback to cached Box fields if /network fails.
        if (cancelled) return;
        setEgress((box.egress as "open" | "deny" | "allowlist") || "open");
        setDomains(box.domains ?? []);
        setInbound((box.inbound as "proxy" | "locked") || "proxy");
      });
    return () => {
      cancelled = true;
    };
  }, [box.id, box.egress, box.domains, box.inbound]);

  const dirty =
    net !== null &&
    (egress !== net.egress ||
      inbound !== net.inbound ||
      JSON.stringify(domains) !== JSON.stringify(net.domains ?? []));

  const addDomainsFromRaw = (raw: string) => {
    const parts = raw
      .split(/[,\n]/)
      .map((s) => s.trim())
      .filter(Boolean);
    if (parts.length === 0) return;
    const next = [...domains];
    for (const part of parts) {
      const check = normalizeDomain(part);
      if (check.error) {
        setDomainErr(check.error);
        return;
      }
      if (check.domain && !next.includes(check.domain)) {
        next.push(check.domain);
      }
    }
    setDomainErr(null);
    setDomains(next);
    setDomainInput("");
  };

  const handleApply = async () => {
    setSaving(true);
    setError(null);
    try {
      const updated = await api.patchNetwork(box.id, {
        egress,
        domains: egress === "allowlist" ? domains : [],
        inbound,
      });
      setNet(updated);
      setEgress(updated.egress);
      setDomains(updated.domains ?? []);
      setInbound(updated.inbound);
      onUpdated();
      onNotify(
        updated.applied === "live"
          ? `Applied live network policy (${updated.egress}) to ${box.id}`
          : `Saved network policy (${updated.egress}) — applies when ${box.id} wakes`,
      );
    } catch (err) {
      setError(err instanceof Error ? err.message : "Failed to apply network policy");
    } finally {
      setSaving(false);
    }
  };

  const handleDiscard = () => {
    if (!net) return;
    setEgress(net.egress);
    setDomains(net.domains ?? []);
    setInbound(net.inbound);
    setDomainErr(null);
    setError(null);
  };

  const badgeLabel =
    (net?.egress ?? egress) === "allowlist"
      ? `Allow list (${(net?.domains ?? domains).length})`
      : (net?.egress ?? egress) === "deny"
        ? "Deny all"
        : "Open";

  return (
    <div className="rounded-[2px] border border-line bg-surface">
      <div className="flex items-center justify-between border-b border-line px-5 py-3.5">
        <div className="flex items-center gap-2 text-[14px] font-medium text-ink">
          <Globe className="h-4 w-4 text-ink-2" />
          Network
        </div>
        <span className="inline-flex items-center gap-1.5 rounded-[2px] border border-line-2 px-2.5 py-1 text-[12px] text-ink-2">
          {badgeLabel}
        </span>
      </div>

      <div className="space-y-5 p-5">
        <div className="flex items-center gap-2.5 rounded-[2px] border border-line bg-surface-2 px-3.5 py-2.5 text-[12.5px] text-ink-2">
          <SlidersHorizontal className="h-3.5 w-3.5 shrink-0 text-ink-3" />
          <span>
            {net?.source?.egress === "box"
              ? "Custom policy set on this box."
              : "Using default egress policy."}{" "}
            Granted Auth v2 login hosts always route through the sealed host proxy.
          </span>
        </div>

        {/* Outbound 3-way selector */}
        <div>
          <div className="mb-2 text-[12px] text-ink-2">
            Outbound <span className="text-ink-3">· what this box can connect to</span>
          </div>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-3">
            <button
              type="button"
              onClick={() => {
                setEgress("open");
                setDomainErr(null);
              }}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-[14.5px] transition ${
                egress === "open"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Globe className="h-5 w-5" />
              Open
            </button>
            <button
              type="button"
              onClick={() => {
                setEgress("deny");
                setDomainErr(null);
              }}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-[14.5px] transition ${
                egress === "deny"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Lock className="h-5 w-5" />
              Deny all
            </button>
            <button
              type="button"
              onClick={() => setEgress("allowlist")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-[14.5px] transition ${
                egress === "allowlist"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <List className="h-5 w-5" />
              Allow list
            </button>
          </div>

          {egress === "deny" && (
            <p className="mt-2 text-[12px] text-ink-3">
              Only granted Auth v2 login hosts
              {net?.logins_hosts && net.logins_hosts.length > 0
                ? ` (${net.logins_hosts.join(", ")})`
                : ""}{" "}
              pass through the host proxy. Direct outbound traffic, git fetch, and package installs are blocked.
            </p>
          )}

          {egress === "allowlist" && (
            <div className="mt-2.5 rounded-[2px] border border-line-2 bg-surface p-2.5">
              <div className="flex flex-wrap items-center gap-1.5">
                {domains.map((d) => (
                  <span
                    key={d}
                    className="inline-flex items-center gap-1.5 rounded-[2px] border border-line-2 bg-surface-2 px-2 py-0.5 font-mono text-[12px] text-ink"
                  >
                    {d}
                    <button
                      type="button"
                      aria-label={`Remove ${d}`}
                      onClick={() => setDomains((prev) => prev.filter((x) => x !== d))}
                      className="text-ink-3 hover:text-err"
                    >
                      <X className="h-3 w-3" />
                    </button>
                  </span>
                ))}
                <input
                  type="text"
                  value={domainInput}
                  onChange={(e) => {
                    setDomainInput(e.target.value);
                    if (domainErr) setDomainErr(null);
                  }}
                  onKeyDown={(e) => {
                    if (e.key === "Enter" || e.key === ",") {
                      e.preventDefault();
                      addDomainsFromRaw(domainInput);
                    } else if (e.key === "Backspace" && !domainInput && domains.length > 0) {
                      setDomains((prev) => prev.slice(0, -1));
                    }
                  }}
                  onBlur={() => {
                    if (domainInput.trim()) addDomainsFromRaw(domainInput);
                  }}
                  placeholder="Add domain (e.g. github.com, *.npmjs.org)"
                  className="min-w-[200px] flex-1 bg-transparent px-1 py-0.5 font-mono text-[12.5px] text-ink placeholder-ink-3"
                />
              </div>
              {domainErr && <div className="mt-1.5 text-[12px] text-err">{domainErr}</div>}
              <p className="mt-2 text-[11.5px] text-ink-3">
                Press Enter or comma to add. <span className="font-mono">*.example.com</span> matches subdomains. Granted login hosts always pass.
              </p>
            </div>
          )}
        </div>

        {/* Inbound 2-way selector */}
        <div>
          <div className="mb-2 text-[12px] text-ink-2">
            Inbound <span className="text-ink-3">· who can reach this box's listening ports</span>
          </div>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button
              type="button"
              onClick={() => setInbound("proxy")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-[14.5px] transition ${
                inbound === "proxy"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Shield className="h-5 w-5" />
              Authenticated preview
            </button>
            <button
              type="button"
              onClick={() => setInbound("locked")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-[14.5px] transition ${
                inbound === "locked"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Lock className="h-5 w-5" />
              Locked (SSH &amp; Console only)
            </button>
          </div>
          <p className="mt-2 text-[12px] text-ink-3">
            Listening ports open via hutchd's isolated preview origin to holders of this console session or a box-scoped key.
          </p>
        </div>

        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-[12.5px] text-err">
            {error}
          </div>
        )}

        <div className="flex flex-wrap items-center gap-2.5">
          <button
            type="button"
            disabled={!dirty || saving}
            onClick={() => void handleApply()}
            className="inline-flex h-8.5 items-center gap-1.5 rounded-[2px] bg-cta px-3.5 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:border disabled:border-line-2 disabled:bg-surface disabled:text-ink-3 disabled:opacity-50"
          >
            <Check className="h-3.5 w-3.5" />
            {saving ? "Applying..." : "Apply"}
          </button>
          {dirty && (
            <button
              type="button"
              onClick={handleDiscard}
              className="h-8.5 rounded-[2px] border border-line-2 px-3 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
            >
              Discard
            </button>
          )}
          <span className="font-mono text-[11.5px] text-ink-3">
            {box.state === "running" ? "Applies live without restarting the VM" : "Saved and applied on next wake"}
          </span>
        </div>
      </div>
    </div>
  );
}
