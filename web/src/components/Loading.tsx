import { useEffect, useRef, useState } from "react";
// mount alone, not ascii.rest/react: that one can load any piece by name, so
// bundling it adds a chunk for every piece in the library.
import { mount, type Piece } from "ascii.rest";
import * as spinners from "ascii.rest/pieces/spinners";

/**
 * A spinner from ascii.rest on its own. The spinners piece is a gallery that
 * centres each spinner in an 11 by 3 slot; this cuts the spinner out of the
 * first slot (columns 3 to 7, rows 1 to rows), so it sits in a line of text.
 */
function single(name: string, rows: number): Piece {
  return {
    meta: { ...spinners.meta, name: "loading", cols: 5, rows, options: {} },
    default: () => {
      const frame = spinners.default({ names: [name], labels: false });
      return (t, env) =>
        frame(t, env)
          .split("\n")
          .slice(1, 1 + rows)
          // Its cells are block and box-drawing characters, one UTF-16 unit each.
          .map((line) => line.slice(3, 8))
          .join("\n");
    },
  };
}

const DOTS = single("dots", 2);
const LINE = single("line", 3);

/** Spinner is ascii.rest's dots spinner, sized to sit in a line of text. */
export function Spinner({ className = "text-ink-3" }: { className?: string | undefined }) {
  const ref = useRef<HTMLPreElement>(null);
  useEffect(() => (ref.current ? mount(ref.current, DOTS) : undefined), []);
  return (
    <pre
      ref={ref}
      role="img"
      aria-label="Loading"
      // The dots never use the top half of their first row, so unshifted they sit low.
      className={`m-0 inline-block shrink-0 -translate-y-[0.35em] font-mono text-[8px] leading-[1] ${className}`}
    />
  );
}

/**
 * LineSpinner is ascii.rest's line spinner, a turning bar. It fills the
 * 20px square of an icon, so a button swaps it in for its icon while it works.
 */
export function LineSpinner({ className = "text-current" }: { className?: string | undefined }) {
  const ref = useRef<HTMLPreElement>(null);
  useEffect(() => (ref.current ? mount(ref.current, LINE) : undefined), []);
  return (
    <pre
      ref={ref}
      role="img"
      aria-label="Loading"
      className={`m-0 flex h-5 w-5 shrink-0 items-center justify-center overflow-hidden font-mono text-[6px] leading-[1] ${className}`}
    />
  );
}

/** How long a load runs before it shows: most finish sooner, and a loader that flashes for a moment reads as a glitch. */
export const LOADING_DELAY_MS = 300;

/**
 * Loading stands in for something still on its way. It stays invisible for the
 * first LOADING_DELAY_MS, so a quick load never flashes, then fades in. It keeps
 * its space from the start, so nothing jumps when it appears.
 */
export function Loading({
  label,
  inline = false,
  className = "",
}: {
  /** What is loading, e.g. "logins". Shown after the spinner. */
  label?: string | undefined;
  /** Sits in a line of text instead of filling its box. */
  inline?: boolean | undefined;
  className?: string | undefined;
}) {
  const [shown, setShown] = useState(false);
  useEffect(() => {
    const t = window.setTimeout(() => setShown(true), LOADING_DELAY_MS);
    return () => window.clearTimeout(t);
  }, []);
  return (
    <div
      role="status"
      aria-live="polite"
      className={`${
        inline ? "inline-flex" : "flex w-full justify-center py-6"
      } items-center gap-2.5 text-ui-meta text-ink-3 transition-opacity duration-200 ${shown ? "opacity-100" : "opacity-0"} ${className}`}
    >
      {shown && <Spinner />}
      {label && <span>{shown ? `Loading ${label}` : ""}</span>}
      {!label && <span className="sr-only">Loading</span>}
    </div>
  );
}

/**
 * Skeletons sketch the shape of what is loading immediately, holding the
 * layout's geometry so real data drops in without shifting the page.
 */
export function SkeletonLine({ width = "100%", className = "" }: { width?: string | undefined; className?: string | undefined }) {
  return <span aria-hidden className={`skeleton skeleton-line block rounded-[2px] ${className}`} style={{ width }} />;
}

/** Widths that look like real text when lines are stacked. */
const WIDTHS = ["72%", "48%", "86%", "60%", "38%", "78%", "54%", "66%"];

/** SkeletonText is a few lines of prose or code. */
export function SkeletonText({ lines = 3, className = "" }: { lines?: number | undefined; className?: string | undefined }) {
  return (
    <div role="status" aria-label="Loading" className={`space-y-2.5 ${className}`}>
      {Array.from({ length: lines }, (_, i) => (
        <SkeletonLine key={i} width={WIDTHS[i % WIDTHS.length]} />
      ))}
    </div>
  );
}

/** SkeletonList is rows of a list, each a title and a quieter line under it. */
export function SkeletonList({ rows = 3, className = "", rowClassName = "px-4 py-3" }: { rows?: number | undefined; className?: string | undefined; rowClassName?: string | undefined }) {
  return (
    <div role="status" aria-label="Loading" className={`divide-y-2 divide-bg ${className}`}>
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className={`space-y-2 ${rowClassName}`}>
          <SkeletonLine width={WIDTHS[(i * 3) % WIDTHS.length]} />
          <SkeletonLine width={WIDTHS[(i * 3 + 4) % WIDTHS.length]} className="opacity-60" />
        </div>
      ))}
    </div>
  );
}

/** SkeletonRows fills a table body: rows of cells matching the table's row height. */
export function SkeletonRows({
  rows = 3,
  cols,
  cellClassName = "px-5 py-4",
  rowHeightClass = "",
}: {
  rows?: number | undefined;
  cols: number;
  cellClassName?: string | undefined;
  /** Optional height class on the inner wrapper to match rows with buttons or two lines of text. */
  rowHeightClass?: string | undefined;
}) {
  return (
    <>
      {Array.from({ length: rows }, (_, r) => (
        <tr key={r} aria-hidden>
          {Array.from({ length: cols }, (_, c) => (
            <td key={c} className={cellClassName}>
              <div className={`flex items-center ${c === cols - 1 ? "justify-end" : ""} ${rowHeightClass}`}>
                <SkeletonLine width={c === cols - 1 ? "40%" : WIDTHS[(r + c * 2) % WIDTHS.length]} />
              </div>
            </td>
          ))}
        </tr>
      ))}
    </>
  );
}
