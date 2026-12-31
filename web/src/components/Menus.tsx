import type { ReactNode } from "react";
import { Button, Menu, MenuItem, MenuTrigger, Popover } from "react-aria-components";

/** A button that opens a menu of ActionItems. label names one that is only an icon. */
export function ActionMenu({
  label,
  disabled = false,
  bordered = false,
  trigger,
  children,
}: {
  label?: string;
  disabled?: boolean;
  /** Drawn as a button of its own, not one of a row. */
  bordered?: boolean;
  trigger: ReactNode;
  children: ReactNode;
}) {
  return (
    <MenuTrigger>
      <Button
        {...(label ? { "aria-label": label } : {})}
        isDisabled={disabled}
        className={`group inline-flex h-11 cursor-pointer items-center gap-2.5 rounded-[2px] border px-3 text-ui-body text-ink outline-none hover:border-line-2 hover:bg-surface-2 data-disabled:opacity-40 data-focus-visible:border-accent-line aria-expanded:border-line-2 aria-expanded:bg-surface-2 ${bordered ? "border-line-2" : "border-transparent"}`}
      >
        {trigger}
      </Button>
      <Popover placement="bottom end" offset={4} className="max-w-80 min-w-56 border border-line-2 bg-bg text-ink shadow-lg outline-none">
        <Menu className="py-1.5 outline-none">{children}</Menu>
      </Popover>
    </MenuTrigger>
  );
}

export function ActionItem({
  icon,
  label,
  hint,
  href,
  disabled = false,
  danger = false,
  onAction,
}: {
  icon: ReactNode;
  label: string;
  hint?: string;
  href?: string;
  disabled?: boolean;
  danger?: boolean;
  onAction?: () => void;
}) {
  return (
    <MenuItem
      textValue={label}
      isDisabled={disabled}
      {...(href ? { href } : {})}
      {...(onAction ? { onAction } : {})}
      className={`flex min-h-11 cursor-pointer items-center gap-3 px-4 py-2 text-ui-body outline-none select-none data-disabled:cursor-default data-disabled:opacity-40 [&>svg]:h-5 [&>svg]:w-5 [&>svg]:shrink-0 ${
        danger ? "text-err data-focused:bg-err-bg" : "text-ink data-focused:bg-surface-2 [&>svg]:text-ink-2"
      }`}
    >
      {icon}
      <span>
        {label}
        {hint && <span className="block text-ui-meta text-ink-3">{hint}</span>}
      </span>
    </MenuItem>
  );
}
