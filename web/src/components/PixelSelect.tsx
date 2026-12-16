import { Button, ListBox, ListBoxItem, Popover, Select, SelectValue } from "react-aria-components";
import { PixelCheck as Check, PixelChevronDown as ChevronDown } from "./PixelIcons";

export interface PixelSelectOption<T extends string = string> {
  value: T;
  label: string;
  disabled?: boolean | undefined;
}

/** Option ids carry a prefix: react-aria treats an empty key as no selection. */
const keyOf = (v: string) => `o:${v}`;

/**
 * The console's dropdown: a bordered box with an optional pixel icon, the
 * value, and a pixel chevron, opening the console's own list (react-aria
 * Select: typeahead, arrow keys and screen-reader labels as a native select).
 */
export function PixelSelect<T extends string>({
  value,
  onChange,
  options,
  icon,
  mono = true,
  ariaLabel,
  className = "",
}: {
  value: T;
  onChange: (value: T) => void;
  options: PixelSelectOption<T>[];
  icon?: React.ReactNode | undefined;
  mono?: boolean | undefined;
  ariaLabel?: string | undefined;
  className?: string | undefined;
}) {
  const font = mono ? "font-mono" : "";
  return (
    <Select
      {...(ariaLabel ? { "aria-label": ariaLabel } : {})}
      value={keyOf(value)}
      disabledKeys={options.filter((o) => o.disabled).map((o) => keyOf(o.value))}
      onChange={(key) => {
        // The chosen option, so onChange gets its typed value back.
        const o = options.find((o) => keyOf(o.value) === key);
        if (o) onChange(o.value);
      }}
      className={`relative w-full ${className}`}
    >
      <Button
        className={`group flex h-11 w-full cursor-pointer items-center gap-2 rounded-[2px] border border-line-2 bg-bg pr-2.5 text-left text-[13px] text-ink outline-none transition-colors hover:border-line-strong data-focus-visible:border-accent-line aria-expanded:border-line-strong ${
          icon ? "pl-2.5" : "pl-3"
        } ${font}`}
      >
        {icon && <span className="flex shrink-0 items-center text-ink-2 [&>svg]:h-5 [&>svg]:w-5">{icon}</span>}
        <SelectValue className="min-w-0 flex-1 truncate" />
        <ChevronDown className="h-5 w-5 shrink-0 text-ink-2 transition-transform duration-150 group-aria-expanded:rotate-180" />
      </Button>
      <Popover
        placement="bottom start"
        offset={4}
        className="min-w-(--trigger-width) border border-line-2 bg-surface text-ink shadow-lg outline-none"
      >
        <ListBox className="max-h-[320px] overflow-y-auto py-1.5 outline-none">
          {options.map((o) => (
            <ListBoxItem
              key={o.value}
              id={keyOf(o.value)}
              textValue={o.label}
              className={`flex cursor-pointer items-center gap-2.5 px-3 py-2 text-[13px] text-ink-2 outline-none select-none transition-colors duration-100 data-disabled:cursor-not-allowed data-disabled:opacity-50 data-focused:bg-surface-3 data-hovered:bg-surface-3 data-selected:text-ink ${font}`}
            >
              {({ isSelected }) => (
                <>
                  <span className="min-w-0 flex-1 truncate">{o.label}</span>
                  {isSelected && <Check className="h-5 w-5 shrink-0 text-accent" />}
                </>
              )}
            </ListBoxItem>
          ))}
        </ListBox>
      </Popover>
    </Select>
  );
}
