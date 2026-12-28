import type { Box, Thread } from "../lib/api";
import { boxStateDot, unsavedWork } from "../lib/states";
import { SkeletonLine } from "./Loading";
import { AgentIcon, PixelChevronRight as ChevronRight, PixelTerminal as Terminal } from "./PixelIcons";
import { useEnvironments } from "../lib/environmentNames";
import { olderConfig } from "../lib/environments";
import type { BoxToCome } from "../lib/fleet";

export type BoxGroup = "needs" | "working" | "asleep";

/** waiting: an agent is waiting on you; unread: it finished and you haven't looked. */
function needsYou(t: Thread) {
  return t.state === "waiting" || !!t.unread;
}

/**
 * Where a box belongs: needs you when an agent waits on it, has output you
 * haven't read, or the box is in a bad state; otherwise by whether it runs.
 */
function boxGroup(b: Box): BoxGroup {
  if ((b.threads ?? []).some(needsYou)) return "needs";
  switch (b.state) {
    case "running":
      return "working";
    case "asleep":
    case "archived":
      return "asleep";
    case "failed":
    case "crashed":
      return "needs";
  }
}

const groups: { key: BoxGroup; label: string }[] = [
  { key: "needs", label: "Needs you" },
  { key: "working", label: "Working" },
  { key: "asleep", label: "Asleep" },
];

export function BoxList({
  loaded,
  boxes,
  toCome,
  onOpen,
}: {
  loaded: boolean;
  boxes: Box[];
  toCome: BoxToCome[];
  onOpen: (id: string) => void;
}) {
  if (!loaded) {
    return (
      <div role="status" aria-label="Loading boxes" className="space-y-7">
        <section>
          <div className="mb-2.5 flex h-[18px] items-center">
            <SkeletonLine width="88px" className="h-[11px]" />
          </div>
          <ul className="divide-y-2 divide-bg overflow-hidden rounded-[2px] bg-surface">
            {[
              ["140px", "220px"],
              ["116px", "184px"],
              ["164px", "205px"],
            ].map(([titleW, metaW], i) => (
              <li key={i} className="flex items-center gap-3 px-4 py-3.5 sm:px-5">
                <span className="skeleton mt-[7px] h-2 w-2 shrink-0 self-start rounded-full" aria-hidden />
                <div className="min-w-0 flex-1">
                  <div className="flex h-[1.45em] items-center text-ui-body">
                    <SkeletonLine width={titleW} />
                  </div>
                  <div className="mt-1 flex h-[1.45em] items-center text-ui-meta">
                    <SkeletonLine width={metaW} className="opacity-60" />
                  </div>
                </div>
                <span className="skeleton h-4 w-4 shrink-0 rounded-[2px] opacity-40" aria-hidden />
              </li>
            ))}
          </ul>
        </section>
      </div>
    );
  }
  if (boxes.length === 0 && toCome.length === 0) {
    return (
      <div className="rounded-[2px] bg-surface px-5 py-10 text-center text-ui-body text-ink-3">
        No boxes match. Click <strong className="text-ink">New</strong> to boot one.
      </div>
    );
  }
  return (
    <div className="space-y-7">
      {toCome.length > 0 && (
        <ul aria-label="Being created" className="divide-y-2 divide-bg overflow-hidden rounded-[2px] bg-surface">
          {toCome.map(({ op, name, waiting }) => (
            <li key={op} className="flex flex-wrap items-baseline gap-x-2.5 px-4 py-3.5 font-mono sm:px-5">
              <span className="text-ui-body font-medium text-ink">{name || "New box"}</span>
              <span className="text-ui-meta text-warn">{waiting || "creating"}</span>
            </li>
          ))}
        </ul>
      )}
      {groups.map(({ key, label }) => {
        const list = boxes.filter((b) => boxGroup(b) === key);
        if (list.length === 0) return null;
        return (
          <section key={key} aria-label={label}>
            <h2 className="mb-2.5 flex items-center gap-2 text-ui-body font-medium tracking-[0.02em] text-ink-2 uppercase">
              {key === "needs" && <span className="h-2 w-2 rounded-full bg-accent" />}
              {label}
              <span className="font-mono text-ink-3">{list.length}</span>
            </h2>
            <ul className="divide-y-2 divide-bg overflow-hidden rounded-[2px] bg-surface">
              {list.map((b) => (
                <li key={b.id}>
                  <BoxRow box={b} onOpen={() => onOpen(b.id)} />
                </li>
              ))}
            </ul>
          </section>
        );
      })}
    </div>
  );
}

function threadSummary(threads: Thread[]) {
  const n = (s: Thread["state"]) => threads.filter((t) => t.state === s).length;
  const parts = [
    n("waiting") && `${n("waiting")} waiting`,
    n("working") && `${n("working")} working`,
    n("verifying") && `${n("verifying")} verifying`,
    n(undefined) && `${n(undefined)} idle`,
  ].filter(Boolean);
  return parts.join(" · ");
}

function BoxRow({ box: b, onOpen }: { box: Box; onOpen: () => void }) {
  const environment = useEnvironments().get(b.environment ?? "");
  const threads = b.threads ?? [];
  const urgent = threads.filter(needsYou);
  // A sleeping box's threads have no live state to count.
  const summary = b.state === "running" ? threadSummary(threads) : "";
  const bad = b.state === "failed" || b.state === "crashed";
  return (
    <button
      type="button"
      onClick={onOpen}
      className="flex w-full items-center gap-3 px-4 py-3.5 text-left hover:bg-surface-2 sm:px-5"
    >
      <span className={`h-2 w-2 shrink-0 self-start rounded-full ${boxStateDot(b.state)} mt-[7px]`} aria-hidden />
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline gap-x-2.5 gap-y-0.5">
          <span className="font-mono text-ui-body font-medium text-ink">{b.id}</span>
          {b.environment && <span className="font-mono text-ui-meta text-ink-3">{environment?.slug ?? b.environment}</span>}
          {olderConfig(b, environment) && <span className="font-mono text-ui-meta text-warn">older config</span>}
          {!!b.warnings?.length && <span className="font-mono text-ui-meta text-warn">problem</span>}
          {b.creating ? (
            <span className="font-mono text-ui-meta text-warn">creating</span>
          ) : (
            b.state !== "running" && (
              <span className={`font-mono text-ui-meta ${bad ? "text-err" : "text-sleep"}`}>{b.state}</span>
            )
          )}
        </div>

        {urgent.map((t) => (
          <div key={t.n} className="mt-1.5 flex min-w-0 items-center gap-2 text-ui-body">
            {t.agent ? (
              <AgentIcon agent={t.agent} className="h-6 w-6 shrink-0 text-ink-2" />
            ) : (
              <Terminal className="h-6 w-6 shrink-0 text-ink-3" />
            )}
            <span className="shrink-0 font-medium text-accent-ink">
              {t.state === "waiting" ? "waiting on you" : "finished"}
            </span>
            <span className="truncate text-ink-2">
              #{t.n} {t.title || t.agent || "shell"}
            </span>
          </div>
        ))}

        <div className="mt-1 flex flex-wrap gap-x-3 gap-y-0.5 font-mono text-ui-meta text-ink-3">
          <span>
            {[b.branch || "main", unsavedWork(b)].filter(Boolean).join(" · ")}
          </span>
          {summary && <span>{summary}</span>}
          {b.machine && <span>{b.machine}</span>}
          {b.profile && <span>profile {b.profile}</span>}
          <span>
            {b.vcpus} vCPU / {Math.round(b.mem_mib / 1024)} GB
          </span>
        </div>
      </div>
      <ChevronRight className="h-5 w-5 shrink-0 text-ink-3" />
    </button>
  );
}
