import type { ReactNode } from "react";
import { SkeletonRows } from "./Loading";

export interface DataColumn {
  header: ReactNode;
  /** Right-align the column (its header; cells align themselves). */
  right?: boolean;
  /** The header is for screen readers only, like an actions column's. */
  srOnly?: boolean;
}

const DENSITY = {
  default: "text-[13.5px] [&_th]:px-5 [&_th]:py-3.5 [&_td]:px-5 [&_td]:py-4",
  compact: "text-[12.5px] [&_th]:px-4 [&_th]:py-3 [&_td]:px-4 [&_td]:py-2.5",
} as const;

/**
 * DataTable is the console's table: the header row, row dividers, padding and
 * the loading and empty rows are its own, so a table's cells carry only their
 * content (no padding classes: the table's CSS sets them). Rows are children,
 * each a `<tr className="hover:bg-surface-2">`.
 */
export function DataTable({
  columns,
  density = "default",
  bordered = true,
  className = "",
  loading = false,
  skeletonRows = 3,
  skeletonRowHeightClass = "h-11",
  empty,
  children,
}: {
  columns: DataColumn[];
  density?: keyof typeof DENSITY;
  /** The table's own border and background; off when a card around it has them. */
  bordered?: boolean;
  /** Extra classes for the scrolling wrapper, such as a top margin. */
  className?: string;
  loading?: boolean;
  skeletonRows?: number;
  /** Height of a skeleton row, to match rows with buttons or two lines of text. */
  skeletonRowHeightClass?: string;
  /** Shown in a single row in place of the children, such as "No webhooks yet.". */
  empty?: ReactNode;
  children?: ReactNode;
}) {
  const wrapper = `overflow-x-auto ${bordered ? "rounded-[2px] border border-line bg-surface" : ""} ${className}`.trim();
  return (
    <div className={wrapper}>
      <table className={`w-full border-collapse text-left ${DENSITY[density]}`}>
        <thead>
          <tr className="border-b border-line text-[11.5px] font-medium text-ink-3">
            {columns.map((col, i) => (
              <th key={i} className={col.right ? "text-right" : undefined}>
                {col.srOnly ? <span className="sr-only">{col.header}</span> : col.header}
              </th>
            ))}
          </tr>
        </thead>
        <tbody className="divide-y divide-line">
          {loading ? (
            <SkeletonRows cols={columns.length} rows={skeletonRows} rowHeightClass={skeletonRowHeightClass} />
          ) : empty ? (
            <tr>
              <td colSpan={columns.length} className="py-6! text-center text-ink-3">
                {empty}
              </td>
            </tr>
          ) : (
            children
          )}
        </tbody>
      </table>
    </div>
  );
}
