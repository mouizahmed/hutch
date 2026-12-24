import type { ReactNode } from "react";
import { Button, Disclosure, DisclosureGroup, DisclosurePanel, Heading, type DisclosureGroupProps } from "react-aria-components";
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
