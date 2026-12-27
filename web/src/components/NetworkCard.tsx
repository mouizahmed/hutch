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
import { api, errText, type Box, type EgressMode, type InboundMode } from "../lib/api";
import { useAction } from "../lib/hooks";
import { normalizeDomain } from "../lib/domain";
import { reloadNetwork, unsaved, type NetworkDraft, type NetworkForm } from "../lib/network";

interface NetworkCardProps {
  box: Box;
  onNotify: (msg: string) => void;
  onUpdated: () => void;
}

export function NetworkCard({ box, onNotify, onUpdated }: NetworkCardProps) {
  const [form, setForm] = useState<NetworkForm | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [retries, setRetries] = useState(0);
  const [domainInput, setDomainInput] = useState("");
  const [domainErr, setDomainErr] = useState<string | null>(null);
  const { busy: saving, error, setError, run } = useAction();
  const boxDomains = box.domains?.join() ?? "";

  useEffect(() => {
    let cancelled = false;
    api.getNetwork(box.id).then(
      (res) => {
        if (cancelled) return;
        setLoadError(null);
        setForm((f) => reloadNetwork(f, res));
      },
      (e: unknown) => !cancelled && setLoadError(errText(e, "no answer")),
    );
    return () => {
      cancelled = true;
    };
  }, [box.id, box.egress, boxDomains, box.inbound, retries]);

  const net = form?.saved;
  const egress = form?.draft.egress ?? "open";
  const domains = form?.draft.domains ?? [];
  const inbound = form?.draft.inbound ?? "proxy";
  const edit = (change: Partial<NetworkDraft>) => setForm((f) => f && { ...f, draft: { ...f.draft, ...change } });
  const setEgress = (next: EgressMode) => edit({ egress: next });
  const setDomains = (next: string[]) => edit({ domains: next });
  const setInbound = (next: InboundMode) => edit({ inbound: next });
  const dirty = form !== null && unsaved(form);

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
    await run("Failed to apply network policy", async () => {
      const updated = await api.patchNetwork(box.id, {
        egress,
        domains: egress === "allowlist" ? domains : [],
        inbound,
      });
      setForm(reloadNetwork(null, updated));
      onUpdated();
      onNotify(
        updated.applied === "live"
          ? `Applied live network policy (${updated.egress}) to ${box.id}`
          : `Saved network policy (${updated.egress}) — applies when ${box.id} wakes`,
      );
    });
  };

  const handleDiscard = () => {
    if (!net) return;
    setForm(reloadNetwork(null, net));
    setDomainErr(null);
    setError(null);
  };

  const badgeLabel =
    net?.egress === "allowlist" ? `Allow list (${net.domains.length})` : net?.egress === "deny" ? "Deny all" : "Open";

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div className="flex items-center gap-2 text-ui-section font-medium text-ink">
          <Globe className="h-5 w-5 text-ink-2" />
          Network
        </div>
        {net && !loadError && (
          <span className="inline-flex items-center gap-1.5 rounded-[2px] border border-line-2 px-2.5 py-1 text-ui-meta text-ink-2">
            {badgeLabel}
          </span>
        )}
      </div>

      {loadError ? (
        <div className="space-y-3 p-5">
          <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
            Couldn't load the network policy: {loadError}
          </div>
          <button type="button" onClick={() => setRetries((n) => n + 1)} className="ui-button-secondary px-4">
            Retry
          </button>
        </div>
      ) : !form ? (
        <div role="status" className="p-5 text-ui-meta text-ink-3">
          Loading...
        </div>
      ) : (
      <div className="space-y-5 p-5">
        {form.changedElsewhere && (
          <div role="status" className="rounded-[2px] border border-warn px-3 py-2 text-ui-meta text-ink">
            This box's network was changed elsewhere. Your edits are kept: Apply saves them, Discard shows what it has now.
          </div>
        )}
        <div className="flex items-center gap-2.5 rounded-[2px] bg-surface-2 px-3.5 py-2.5 text-ui-meta text-ink-2">
          <SlidersHorizontal className="h-5 w-5 shrink-0 text-ink-3" />
          <span>
            {net?.source?.egress === "box"
              ? "Custom policy set on this box."
              : "Using default egress policy."}{" "}
            Granted Auth v2 login hosts always route through the sealed host proxy.
          </span>
        </div>

        {/* Outbound 3-way selector */}
        <div>
          <div className="mb-2 text-ui-meta text-ink-2">
            Outbound <span className="text-ink-3">· what this box can connect to</span>
          </div>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-3">
            <button
              type="button"
              onClick={() => {
                setEgress("open");
                setDomainErr(null);
              }}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-ui-body transition ${
                egress === "open"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Globe className="h-4 w-4" />
              Open
            </button>
            <button
              type="button"
              onClick={() => {
                setEgress("deny");
                setDomainErr(null);
              }}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-ui-body transition ${
                egress === "deny"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Lock className="h-4 w-4" />
              Deny all
            </button>
            <button
              type="button"
              onClick={() => setEgress("allowlist")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-ui-body transition ${
                egress === "allowlist"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <List className="h-4 w-4" />
              Allow list
            </button>
          </div>

          {egress === "deny" && (
            <p className="mt-2 text-ui-meta text-ink-3">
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
                    className="inline-flex items-center gap-1.5 rounded-[2px] border border-line-2 bg-surface-2 px-2 py-0.5 font-mono text-ui-meta text-ink"
                  >
                    {d}
                    <button
                      type="button"
                      aria-label={`Remove ${d}`}
                      onClick={() => setDomains(domains.filter((x) => x !== d))}
                      className="text-ink-3 hover:text-err"
                    >
                      <X className="h-5 w-5" />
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
                      setDomains(domains.slice(0, -1));
                    }
                  }}
                  onBlur={() => {
                    if (domainInput.trim()) addDomainsFromRaw(domainInput);
                  }}
                  placeholder="Add domain (e.g. github.com, *.npmjs.org)"
                  className="min-w-[200px] flex-1 bg-transparent px-1 py-0.5 font-mono text-ui-meta text-ink placeholder-ink-3"
                />
              </div>
              {domainErr && <div className="mt-1.5 text-ui-meta text-err">{domainErr}</div>}
              <p className="mt-2 text-ui-meta text-ink-3">
                Press Enter or comma to add. <span className="font-mono">*.example.com</span> matches subdomains. Granted login hosts always pass.
              </p>
            </div>
          )}
        </div>

        {/* Inbound 2-way selector */}
        <div>
          <div className="mb-2 text-ui-meta text-ink-2">
            Inbound <span className="text-ink-3">· who can reach this box's listening ports</span>
          </div>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <button
              type="button"
              onClick={() => setInbound("proxy")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-ui-body transition ${
                inbound === "proxy"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Shield className="h-4 w-4" />
              Authenticated preview
            </button>
            <button
              type="button"
              onClick={() => setInbound("locked")}
              className={`flex h-12 items-center justify-center gap-2.5 rounded-[2px] border text-ui-body transition ${
                inbound === "locked"
                  ? "border-accent-line bg-accent-bg font-medium text-ink"
                  : "border-line-2 bg-surface text-ink-2 hover:border-line-strong hover:text-ink"
              }`}
            >
              <Lock className="h-4 w-4" />
              Locked (SSH &amp; Console only)
            </button>
          </div>
          <p className="mt-2 text-ui-meta text-ink-3">
            Listening ports open via hutchd's isolated preview origin to holders of this console session, a box-scoped key, or a share link. Locked also refuses share links.
          </p>
        </div>

        {error && (
          <div className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">
            {error}
          </div>
        )}

        <div className="flex flex-wrap items-center gap-2.5">
          <button
            type="button"
            disabled={!dirty || saving || !!box.creating}
            onClick={() => void handleApply()}
            className="inline-flex ui-button-primary items-center gap-1.5 px-4 disabled:border disabled:border-line-2 disabled:bg-surface disabled:text-ink-3 disabled:opacity-50"
          >
            <Check className="h-4 w-4" />
            {saving ? "Applying..." : "Apply"}
          </button>
          {dirty && (
            <button
              type="button"
              onClick={handleDiscard}
              className="ui-button-secondary px-4"
            >
              Discard
            </button>
          )}
          <span className="font-mono text-ui-meta text-ink-3">
            {box.creating
              ? "Can't be changed while the box is being created"
              : box.state === "running"
                ? "Applies live without restarting the VM"
                : "Saved and applied on next wake"}
          </span>
        </div>
      </div>
      )}
    </div>
  );
}
