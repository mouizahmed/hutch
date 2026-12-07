import { useCallback, useEffect, useState } from "react";
import {
  PixelArrowLeft as ArrowLeft,
  PixelCheck as Check,
  PixelCopy as Copy,
  PixelPlay as Play,
  PixelRefresh as RefreshCw,
} from "./PixelIcons";
import { copyText } from "../lib/clipboard";
import { api, APIError, type Box, type BoxDiff } from "../lib/api";

interface DiffViewProps {
  box: Box;
  onBack: () => void;
  onWake: () => Promise<void>;
}

export function DiffView({ box, onBack, onWake }: DiffViewProps) {
  const [diff, setDiff] = useState<BoxDiff | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [asleepGate, setAsleepGate] = useState(box.state !== "running");
  const [copied, setCopied] = useState(false);
  const [waking, setWaking] = useState(false);

  const load = useCallback(
    async (wake = false) => {
      setLoading(true);
      setError(null);
      try {
        const res = await api.diffBox(box.id, wake);
        setDiff(res);
        setAsleepGate(false);
      } catch (err) {
        if (err instanceof APIError && err.code === "box_asleep") {
          setAsleepGate(true);
        } else {
          setError(err instanceof Error ? err.message : "Failed to load diff");
        }
      } finally {
        setLoading(false);
      }
    },
    [box.id],
  );

  useEffect(() => {
    if (box.state === "running") {
      setAsleepGate(false);
      void load(false);
    } else {
      setAsleepGate(true);
    }
  }, [box.state, load]);

  const handleWakeAndLoad = async () => {
    setWaking(true);
    try {
      await onWake();
      await load(true);
    } finally {
      setWaking(false);
    }
  };

  const copyPatch = async () => {
    if (!diff?.diff) return;
    await copyText(diff.diff);
    setCopied(true);
    setTimeout(() => setCopied(false), 1800);
  };

  const files = (diff?.status ?? "")
    .split("\n")
    .map((l) => l.trimEnd())
    .filter(Boolean);

  return (
    <div className="w-full">
      <button
        type="button"
        onClick={onBack}
        className="mb-5 inline-flex items-center gap-2 text-[14px] text-ink-2 hover:text-ink"
      >
        <ArrowLeft className="h-4.5 w-4.5" />
        {box.id}
      </button>

      <div className="mb-5 flex flex-wrap items-end justify-between gap-3">
        <div>
          <h1 className="text-[28px] font-medium tracking-[-0.02em]">Working tree diff</h1>
          <div className="mt-1 font-mono text-[12.5px] text-ink-2">
            {diff?.branch || box.branch || "HEAD"} · {box.changes ?? files.length} changed · {box.unpushed ?? 0} unpushed
          </div>
        </div>
        <div className="flex items-center gap-2">
          {diff?.diff && (
            <button
              type="button"
              onClick={() => void copyPatch()}
              className="inline-flex h-8.5 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2"
            >
              {copied ? <Check className="h-3.5 w-3.5 text-ok" /> : <Copy className="h-3.5 w-3.5" />}
              {copied ? "Copied patch" : "Copy patch"}
            </button>
          )}
          <button
            type="button"
            disabled={loading || asleepGate}
            onClick={() => void load(false)}
            className="inline-flex h-8.5 items-center gap-1.5 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-45"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${loading ? "animate-spin" : ""}`} />
            Refresh
          </button>
        </div>
      </div>

      {asleepGate ? (
        <div className="rounded-[2px] border border-line bg-surface p-8 text-center">
          <div className="text-[14px] font-medium text-ink">
            Box <span className="font-mono">{box.id}</span> is {box.state}
          </div>
          <p className="mt-1 text-[13px] text-ink-2">
            Last reported: {box.changes ?? 0} changed files, {box.unpushed ?? 0} unpushed commits. Reading live diff requires waking the VM.
          </p>
          <button
            type="button"
            disabled={waking}
            onClick={() => void handleWakeAndLoad()}
            className="mt-4 inline-flex h-9 items-center gap-2 rounded-[2px] bg-cta px-4 text-[13px] font-medium text-cta-ink hover:bg-cta-hover disabled:opacity-50"
          >
            <Play className="h-3.5 w-3.5" />
            {waking ? "Waking..." : "Wake & load diff"}
          </button>
        </div>
      ) : error ? (
        <div className="rounded-[2px] border border-err-line bg-err-bg px-4 py-3 text-[13px] text-err">{error}</div>
      ) : (
        <div className="grid grid-cols-1 gap-4 lg:grid-cols-[260px_minmax(0,1fr)]">
          <div className="rounded-[2px] border border-line bg-surface">
            <div className="border-b border-line px-3.5 py-2.5 text-[12px] font-medium text-ink-2">
              Changed files ({files.length})
            </div>
            <div className="divide-y divide-line">
              {files.length === 0 ? (
                <div className="p-3.5 text-[12.5px] text-ink-3">Working tree is clean.</div>
              ) : (
                files.map((line, i) => (
                  <div key={i} className="truncate px-3.5 py-2 font-mono text-[12px] text-ink-2">
                    {line}
                  </div>
                ))
              )}
            </div>
          </div>

          <div className="overflow-hidden rounded-[2px] border border-line bg-surface">
            {loading && !diff ? (
              <div className="p-6 text-[13px] text-ink-3">Loading unified diff...</div>
            ) : diff?.diff.trim() ? (
              <div className="overflow-x-auto py-2 font-mono text-[12px] leading-5">
                {diff.diff.split("\n").map((line, idx) => {
                  let cls = "text-ink-2";
                  if (line.startsWith("+") && !line.startsWith("+++")) {
                    cls = "bg-[var(--add-bg)] text-[var(--add-text)]";
                  } else if (line.startsWith("-") && !line.startsWith("---")) {
                    cls = "bg-[var(--del-bg)] text-[var(--del-text)]";
                  } else if (line.startsWith("@@")) {
                    cls = "bg-[var(--hunk-bg)] text-[var(--hunk-text)]";
                  } else if (line.startsWith("diff --git") || line.startsWith("+++") || line.startsWith("---")) {
                    cls = "font-medium text-ink";
                  }
                  return (
                    <div key={idx} className={`whitespace-pre px-4 ${cls}`}>
                      {line || " "}
                    </div>
                  );
                })}
              </div>
            ) : (
              <div className="p-6 text-[13px] text-ink-3">No unstaged or staged diff.</div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
