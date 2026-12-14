import { useState } from "react";
import { PixelCopy as Copy, PixelClose as X } from "./PixelIcons";
import { PixelSelect } from "./PixelSelect";
import { api, errText, type PortShare } from "../lib/api";
import { copyText } from "../lib/clipboard";

const expiries = [
  { value: "1h", label: "1 hour" },
  { value: "24h", label: "24 hours" },
  { value: "7d", label: "7 days" },
  { value: "30d", label: "30 days" },
];

/**
 * Makes a share link for one box port: pick how long it works, then copy the
 * link, which is shown only here.
 */
export function PortShareForm({
  boxId,
  port,
  onCreated,
  onClose,
  onNotify,
}: {
  boxId: string;
  port: number;
  onCreated: (share: PortShare) => void;
  onClose: () => void;
  onNotify: (msg: string) => void;
}) {
  const [expiresIn, setExpiresIn] = useState("24h");
  const [link, setLink] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const create = async () => {
    setBusy(true);
    setError(null);
    try {
      const res = await api.createShare(boxId, port, expiresIn);
      setLink(res.url);
      onCreated(res.share);
    } catch (err) {
      setError(errText(err, "Failed to share the port"));
    } finally {
      setBusy(false);
    }
  };

  const copy = async () => {
    if (!link) return;
    try {
      await copyText(link);
      onNotify(`Copied the share link for :${port}`);
    } catch (err) {
      onNotify(errText(err, "Failed to copy the link"));
    }
  };

  return (
    <div className="border-t border-line bg-surface-2 px-5 py-3">
      {link ? (
        <>
          <div className="mb-2 text-[11.5px] text-ink-2">
            Anyone with this link can open <span className="font-mono">:{port}</span>, and nothing else, until it
            expires or you revoke it. It's shown only now.
          </div>
          <div className="flex gap-2">
            <input
              readOnly
              aria-label={`Share link for port ${port}`}
              value={link}
              onFocus={(e) => e.currentTarget.select()}
              className="h-11 min-w-0 flex-1 rounded-[2px] border border-line-2 bg-surface px-2.5 font-mono text-[11.5px] text-ink"
            />
            <button
              type="button"
              onClick={() => void copy()}
              className="inline-flex h-11 items-center gap-1.5 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink hover:border-line-strong hover:bg-surface"
            >
              <Copy className="h-3.5 w-3.5" />
              Copy
            </button>
            <button
              type="button"
              aria-label="Close"
              onClick={onClose}
              className="inline-flex h-11 items-center rounded-[2px] border border-line-2 px-3 text-ink-2 hover:border-line-strong hover:text-ink"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        </>
      ) : (
        <div className="flex flex-wrap items-center gap-2">
          <span className="text-[12px] text-ink-2">
            Share <span className="font-mono">:{port}</span> for
          </span>
          <div className="w-36">
            <PixelSelect ariaLabel="Link expiry" value={expiresIn} onChange={setExpiresIn} options={expiries} mono={false} />
          </div>
          <button
            type="button"
            disabled={busy}
            onClick={() => void create()}
            className="h-11 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-50"
          >
            {busy ? "Creating..." : "Create link"}
          </button>
          <button
            type="button"
            onClick={onClose}
            className="h-11 rounded-[2px] border border-line-2 px-4 text-[13px] text-ink-2 hover:border-line-strong hover:text-ink"
          >
            Cancel
          </button>
          {error && <div className="w-full text-[11.5px] text-err">{error}</div>}
        </div>
      )}
    </div>
  );
}

/** A box's live share links, each with a Revoke button. */
export function ShareList({
  boxId,
  shares,
  onRevoked,
  onNotify,
}: {
  boxId: string;
  shares: PortShare[];
  onRevoked: (id: string) => void;
  onNotify: (msg: string) => void;
}) {
  if (shares.length === 0) return null;
  const revoke = async (sh: PortShare) => {
    try {
      await api.deleteShare(boxId, sh.id);
      onRevoked(sh.id);
      onNotify(`Revoked the share link for :${sh.port}`);
    } catch (err) {
      onNotify(errText(err, "Failed to revoke the share link"));
    }
  };
  return (
    <div className="border-t border-line">
      <div className="px-5 pt-3 text-[11.5px] text-ink-2">Share links</div>
      <div className="divide-y divide-line">
        {shares.map((sh) => (
          <div key={sh.id} className="flex items-center justify-between gap-2 px-5 py-2.5">
            <div className="min-w-0">
              <span className="font-mono text-[12.5px] font-medium text-ink">:{sh.port}</span>
              <span className="ml-2 font-mono text-[11.5px] text-ink-3">{sh.id}</span>
              <div className="text-[11.5px] text-ink-3">
                expires {new Date(sh.expires).toLocaleString()} · last used{" "}
                {sh.last_used ? new Date(sh.last_used).toLocaleString() : "never"}
              </div>
            </div>
            <button
              type="button"
              aria-label={`Revoke share link ${sh.id}`}
              onClick={() => void revoke(sh)}
              className="h-11 shrink-0 rounded-[2px] border border-line-2 px-4 text-[13px] text-err hover:border-err-line hover:bg-err-bg"
            >
              Revoke
            </button>
          </div>
        ))}
      </div>
    </div>
  );
}
