import type { ReactNode } from "react";
import { Cell, CheckboxButton, CheckboxField, Column, Row, type RowProps, Table, TableBody, TableHeader, useTableOptions } from "react-aria-components";
import { SkeletonLine } from "./Loading";
import type { RowSelection } from "./Selection";

export interface DataColumn {
  header: ReactNode;
  /** Right-align the column (its header; cells align themselves). */
  right?: boolean;
  /** The header is for screen readers only, like an actions column's. */
  srOnly?: boolean;
  /** Classes of its header cell, such as those that hide it on a phone; its cells need them too. */
  className?: string;
}

const DENSITY = {
  default: "text-ui-body [&_th]:px-5 [&_th]:py-3.5 [&_td]:px-5 [&_td]:py-4",
  compact: "text-ui-body [&_th]:px-4 [&_th]:py-3 [&_td]:px-4 [&_td]:py-2.5",
} as const;

/** A row's tick box, or with "Select all" in the header, every row's. react-aria names and wires it. */
function Tick() {
  return (
    <CheckboxField slot="selection">
      <CheckboxButton className="-my-4 flex cursor-pointer py-4 pr-3 pl-5 data-disabled:cursor-default data-disabled:opacity-40">
        <span className="tick" aria-hidden />
      </CheckboxButton>
    </CheckboxField>
  );
}

/** A row of a DataTable, its cells react-aria's Cell. With onAction, a click or Enter on it does that. */
export function DataRow({ children, className = "", ...row }: Omit<RowProps<object>, "className" | "children"> & { className?: string; children: ReactNode }) {
  const { selectionMode } = useTableOptions();
  return (
    <Row {...row} className={`inset-focus hover:bg-surface-2 data-selected:bg-surface-2 ${row.onAction ? "cursor-pointer" : ""} ${className}`}>
      {selectionMode === "multiple" && (
        <Cell className="w-px px-0! inset-focus">
          <Tick />
        </Cell>
      )}
      {children}
    </Row>
  );
}

/**
 * DataTable is the console's table: the header row, row dividers, padding and
 * the loading and empty rows are its own, so a table's cells carry only their
 * content (no padding classes: the table's CSS sets them). Rows are children,
 * each a DataRow. A button in a row that has an onAction or a tick box must be
 * react-aria's, or pressing it does the row's action, or ticks it, too.
 */
export function DataTable({
  label,
  columns,
  selection,
  density = "default",
  bordered = true,
  className = "",
  loading = false,
  skeletonRows = 3,
  skeletonRowHeightClass = "h-11",
  empty,
  children,
}: {
  /** What it lists, for screen readers. */
  label: string;
  columns: DataColumn[];
  /** Gives the rows tick boxes. */
  selection?: RowSelection;
  density?: keyof typeof DENSITY;
  /** The table's own border and background; off when a card around it has them. */
  bordered?: boolean;
  className?: string;
  loading?: boolean;
  skeletonRows?: number;
  /** Height of a skeleton row, to match rows with buttons or two lines of text. */
  skeletonRowHeightClass?: string;
  /** Shown in a single row in place of the children, such as "No webhooks yet.". */
  empty?: ReactNode;
  children?: ReactNode;
}) {
  const wrapper = `relative overflow-x-auto ${bordered ? "rounded-[2px] bg-surface" : ""} ${className}`.trim();
  return (
    <div className={wrapper}>
      <Table
        aria-label={label}
        aria-busy={loading}
        {...(selection ? { selectionMode: "multiple", ...selection } : {})}
        disabledBehavior="selection"
        className={`w-full border-collapse text-left outline-none ${DENSITY[density]}`}
      >
        <TableHeader className="border-b-2 border-bg text-ui-meta font-medium text-ink-3">
          {selection && (
            <Column className="w-px px-0! inset-focus">
              <Tick />
            </Column>
          )}
          {columns.map((col, i) => (
            <Column key={i} isRowHeader={i === 0} className={`inset-focus ${col.right ? "text-right" : ""} ${col.className ?? ""}`}>
              {col.srOnly ? <span className="sr-only">{col.header}</span> : col.header}
            </Column>
          ))}
        </TableHeader>
        <TableBody className="divide-y-2 divide-bg" renderEmptyState={() => <div className="py-2 text-center text-ink-3">{empty}</div>}>
          {loading
            ? Array.from({ length: skeletonRows }, (_, r) => (
                <DataRow key={`loading-${r}`} isDisabled>
                  {columns.map((col, c) => (
                    <Cell key={c} className={col.className ?? ""}>
                      <div className={`flex items-center ${skeletonRowHeightClass}`}>
                        <SkeletonLine width={["72%", "48%", "60%"][(r + c) % 3]} />
                      </div>
                    </Cell>
                  ))}
                </DataRow>
              ))
            : empty
              ? null
              : children}
        </TableBody>
      </Table>
    </div>
  );
}
