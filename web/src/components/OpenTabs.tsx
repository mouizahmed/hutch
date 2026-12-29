import type { ReactNode, WheelEvent as ReactWheelEvent } from "react";
import { PixelClose as X } from "./PixelIcons";

/** As a tab's ref while it's the selected one, scrolls it into view. */
const showTab = (tab: HTMLElement | null) => tab?.scrollIntoView({ block: "nearest", inline: "nearest" });

/** A plain wheel scrolls the row sideways. Shift and trackpads already do; Ctrl zooms. */
const wheelSideways = (e: ReactWheelEvent<HTMLElement>) => {
  if (e.shiftKey || e.ctrlKey || e.deltaX) return;
  // Some browsers count lines, not pixels.
  e.currentTarget.scrollLeft += e.deltaY * (e.deltaMode === WheelEvent.DOM_DELTA_LINE ? 16 : 1);
};

/** A row of OpenTabs that scrolls sideways: a box's terminals, or its open files. */
export function OpenTabs({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div role="tablist" aria-label={label} onWheel={wheelSideways} className="flex min-w-0 flex-1 items-stretch overflow-x-auto">
      {children}
    </div>
  );
}

/** One open thing, closed with its button or a middle click. */
export function OpenTab({
  name,
  title,
  active,
  closing = false,
  onSelect,
  onClose,
  children,
}: {
  /** What its close button closes. */
  name: string;
  title: string;
  active: boolean;
  closing?: boolean;
  onSelect: () => void;
  onClose: () => void;
  children: ReactNode;
}) {
  return (
    <div
      ref={active ? showTab : undefined}
      role="tab"
      aria-selected={active}
      title={`${title} (middle-click to close)`}
      onClick={onSelect}
      onAuxClick={(e) => {
        if (e.button === 1) {
          e.preventDefault();
          onClose();
        }
      }}
      className={`group relative flex shrink-0 cursor-pointer items-center gap-1.5 border-r border-line pr-1.5 pl-3 font-mono text-ui-meta transition ${
        active
          ? "bg-accent-bg text-ink after:absolute after:inset-x-0 after:bottom-0 after:h-[2px] after:bg-accent"
          : "text-ink-2 hover:bg-surface-2 hover:text-ink"
      } ${closing ? "opacity-45" : ""}`}
    >
      {children}
      <button
        type="button"
        disabled={closing}
        title={`Close ${name}`}
        aria-label={`Close ${name}`}
        onClick={(e) => {
          e.stopPropagation();
          onClose();
        }}
        className={`ml-0.5 inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-[2px] transition hover:bg-err-bg hover:text-err ${
          active ? "text-ink-2" : "text-ink-3 opacity-60 group-hover:opacity-100"
        }`}
      >
        <X className="h-5 w-5" />
      </button>
    </div>
  );
}
