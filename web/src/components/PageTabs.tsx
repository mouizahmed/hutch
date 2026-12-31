import type { ReactNode } from "react";
import { Tab, TabList, TabPanel, Tabs } from "react-aria-components";

/** A page's sections. Children, if any, are their TabSections. */
export function PageTabs<T extends string>({
  label,
  tabs,
  active,
  onChange,
  children,
}: {
  label: string;
  tabs: readonly (readonly [id: T, title: ReactNode])[];
  active: T;
  onChange: (tab: T) => void;
  children?: ReactNode;
}) {
  return (
    <Tabs
      selectedKey={active}
      onSelectionChange={(key) => {
        const tab = tabs.find(([id]) => id === key);
        if (tab) onChange(tab[0]);
      }}
    >
      <TabList aria-label={label} className="flex items-center gap-6 border-b border-line">
        {tabs.map(([id, title]) => (
          <Tab
            key={id}
            id={id}
            className="-mb-px cursor-pointer border-b-2 border-transparent pb-2.5 text-ui-body font-medium text-ink-2 outline-none transition-colors data-focus-visible:text-ink data-hovered:text-ink data-selected:border-accent data-selected:text-ink"
          >
            {title}
          </Tab>
        ))}
      </TabList>
      {children}
    </Tabs>
  );
}

/** A tab's cards. They stay while another tab shows, so an edit under way isn't lost. */
export function TabSection({ id, children }: { id: string; children: ReactNode }) {
  return (
    <TabPanel id={id} shouldForceMount className="mt-6 space-y-6 outline-none data-inert:hidden">
      {children}
    </TabPanel>
  );
}
