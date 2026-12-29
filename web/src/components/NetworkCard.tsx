import { useEffect, useState } from "react";
import { PixelClose as X } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { SettingRow } from "./Sections";
import { api, errText, type Box, type EgressMode, type InboundMode } from "../lib/api";
import { useAction } from "../lib/hooks";
import { normalizeDomain } from "../lib/domain";
import { reloadNetwork, unsaved, type NetworkDraft, type NetworkForm } from "../lib/network";

const OUTBOUND: Record<EgressMode, { label: string; help: string }> = {
  open: { label: "Open", help: "The box can connect to anything." },
  allowlist: { label: "Allow list", help: "The box can connect only to these domains." },
  deny: { label: "Deny all", help: "The box can't connect out, so git fetch and package installs fail." },
};
const INBOUND: Record<InboundMode, { label: string; help: string }> = {
  proxy: { label: "Previews", help: "Its ports open to you, to its API keys and through share links." },
  locked: { label: "Locked", help: "Its ports can't be opened or shared. SSH and the console still work." },
};
const choices = <T extends string>(modes: Record<T, { label: string }>) =>
  (Object.keys(modes) as T[]).map((value) => ({ value, label: modes[value].label }));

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

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">Network</h2>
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
      <div className="divide-y-2 divide-bg">
        {form.changedElsewhere && (
          <div role="status" className="px-5 py-3 text-ui-meta text-warn">
            This box's network was changed elsewhere. Your edits are kept: Apply saves them, Discard shows what it has now.
          </div>
        )}
        <div>
          <SettingRow title="Outbound" help={OUTBOUND[egress].help}>
            <PixelSelect
              ariaLabel="Outbound"
              value={egress}
              onChange={(next) => {
                setEgress(next);
                setDomainErr(null);
              }}
              options={choices(OUTBOUND)}
              className="max-w-[280px]"
            />
          </SettingRow>
          {egress !== "open" && !!net?.logins_hosts?.length && (
            <p className="px-5 pb-3.5 text-ui-meta text-ink-3">
              Always allowed, for its logins: <span className="font-mono">{net.logins_hosts.join(", ")}</span>
            </p>
          )}
          {egress === "allowlist" && (
            <div className="mx-5 mb-3.5 rounded-[2px] border border-line-2 bg-bg p-2.5">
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
                Press Enter or comma to add. <span className="font-mono">*.example.com</span> matches subdomains.
              </p>
            </div>
          )}
        </div>
        <SettingRow title="Inbound" help={INBOUND[inbound].help}>
          <PixelSelect ariaLabel="Inbound" value={inbound} onChange={setInbound} options={choices(INBOUND)} className="max-w-[280px]" />
        </SettingRow>
        {error && (
          <div role="alert" className="px-5 py-3 text-ui-meta text-err">
            {error}
          </div>
        )}
        {dirty && (
          <div className="flex flex-wrap items-center gap-2.5 px-5 py-3">
            <button
              type="button"
              disabled={saving || !!box.creating}
              onClick={() => void handleApply()}
              className="ui-button-primary border border-cta px-4 disabled:opacity-45"
            >
              {saving ? "Applying..." : "Apply"}
            </button>
            <button type="button" onClick={handleDiscard} className="ui-button-secondary px-4">
              Discard
            </button>
            <span className="text-ui-meta text-ink-3">
              {box.creating
                ? "It can't be changed while the box is being created."
                : box.state === "running"
                  ? "Applies at once, without a restart."
                  : "Applies when the box wakes."}
            </span>
          </div>
        )}
      </div>
      )}
    </div>
  );
}
