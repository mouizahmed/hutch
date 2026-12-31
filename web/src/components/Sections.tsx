import { useState, type ReactNode } from "react";
import { Button, Disclosure, DisclosureGroup, DisclosurePanel, Heading, type DisclosureGroupProps } from "react-aria-components";
import { SkeletonField, SkeletonLine } from "./Loading";
import { PixelChevronRight as ChevronRight } from "./PixelIcons";

/** A dialog's optional parts, edge to edge. One is open at a time, so the dialog stays short. */
export function Sections(props: Pick<DisclosureGroupProps, "expandedKeys" | "onExpandedChange" | "children">) {
  return <DisclosureGroup {...props} className="-mx-5 divide-y-2 divide-bg border-y-2 border-bg" />;
}

export function Section({ id, title, children }: { id: string; title: string; children: ReactNode }) {
  return (
    <Disclosure id={id}>
      <Heading>
        <Button
          slot="trigger"
          className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-5 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink"
        >
          <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
          <span className="truncate">{title}</span>
        </Button>
      </Heading>
      <DisclosurePanel>
        <div className="space-y-2 px-5 pt-1 pb-3">{children}</div>
      </DisclosurePanel>
    </Disclosure>
  );
}

/** Rows of a divided card, folded under a line that names them. */
export function FoldedRows({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Disclosure>
      <Heading>
        <Button slot="trigger" className="group inset-focus flex h-11 w-full cursor-pointer items-center gap-2 px-5 text-left text-ui-meta text-ink-2 outline-none hover:bg-surface-2 hover:text-ink">
          <ChevronRight className="h-4 w-4 shrink-0 transition-transform group-aria-expanded:rotate-90" />
          {title}
        </Button>
      </Heading>
      <DisclosurePanel>
        <div className="divide-y-2 divide-bg border-t-2 border-bg">{children}</div>
      </DisclosurePanel>
    </Disclosure>
  );
}

/** A page's card that folds to its header. The browser remembers how it was left, by id. Actions are buttons beside the title. */
export function FoldingCard({ id, title, note, actions, startOpen = false, children }: { id: string; title: ReactNode; note?: ReactNode; actions?: ReactNode; startOpen?: boolean; children: ReactNode }) {
  const key = `hutch.card.${id}`;
  const [open, setOpen] = useState(() => {
    try {
      const saved = localStorage.getItem(key);
      return saved ? saved === "open" : startOpen;
    } catch {
      return startOpen;
    }
  });
  return (
    <Disclosure
      isExpanded={open}
      onExpandedChange={(next) => {
        setOpen(next);
        try {
          localStorage.setItem(key, next ? "open" : "folded");
        } catch {
          // It starts over next time.
        }
      }}
      className="rounded-[2px] bg-surface"
    >
      <div className={`relative flex flex-wrap items-center hover:bg-surface-2 ${open ? "border-b-2 border-bg" : ""}`}>
        <Heading level={2} className="min-w-0 flex-1 basis-60 text-ui-section font-medium text-ink">
          <Button
            slot="trigger"
            className="group ui-card-header inset-focus w-full cursor-pointer justify-start! border-b-0! bg-transparent! text-left outline-none after:absolute after:inset-0"
          >
            <ChevronRight className="h-6 w-6 shrink-0 text-ink-3 transition-transform group-aria-expanded:rotate-90" />
            {title}
            {note && <span className="ml-auto text-ui-meta font-normal text-ink-2">{note}</span>}
          </Button>
        </Heading>
        {actions && <div className="pointer-events-none relative flex flex-wrap items-center gap-2 px-5 py-2 *:pointer-events-auto max-sm:pt-0">{actions}</div>}
      </div>
      <DisclosurePanel>{children}</DisclosurePanel>
    </Disclosure>
  );
}

/** A card while its rows load: its title is known already. */
export function SkeletonCard({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">{title}</h2>
        {action}
      </div>
      {children}
    </div>
  );
}

/** SettingRows on their way. */
export function SettingRowsSkeleton({ rows }: { rows: number }) {
  return (
    <div role="status" aria-label="Loading settings" className="divide-y-2 divide-bg">
      {Array.from({ length: rows }, (_, i) => (
        <div key={i} className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 px-5 py-3.5">
          <div className="min-w-0 flex-1 basis-60 space-y-2">
            <SkeletonLine width={i % 2 ? "72px" : "96px"} />
            <SkeletonLine width={i % 2 ? "62%" : "48%"} className="opacity-60" />
          </div>
          <SkeletonField className="w-full max-w-[280px]" />
        </div>
      ))}
    </div>
  );
}

/** One setting in a card: what it is on the left, its control on the right. */
export function SettingRow({ title, help, warning, children }: { title: ReactNode; help: ReactNode; warning?: string | undefined; children: ReactNode }) {
  return (
    <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 px-5 py-3.5">
      <div className="min-w-0 flex-1 basis-60">
        <div className="text-ui-body font-medium text-ink">{title}</div>
        <div className="mt-0.5 text-ui-meta text-ink-3">{help}</div>
        {warning && <p className="mt-0.5 text-ui-meta text-warn">{warning}</p>}
      </div>
      {children}
    </div>
  );
}
