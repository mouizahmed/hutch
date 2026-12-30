import type { ReactNode } from "react";
import { Button } from "react-aria-components";
import { PixelTrash as Trash2 } from "./PixelIcons";

export function ActionButton({
  icon,
  danger = false,
  disabled = false,
  onClick,
  children,
}: {
  icon: ReactNode;
  danger?: boolean;
  disabled?: boolean;
  onClick: () => void;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={`inline-flex h-11 shrink-0 items-center gap-1.5 rounded-[2px] border border-transparent px-3 text-ui-body leading-none font-medium text-ink-2 transition-colors disabled:pointer-events-none disabled:opacity-40 [&>svg]:h-6 [&>svg]:w-6 ${
        danger ? "hover:border-err-line hover:bg-err-bg hover:text-err" : "hover:border-line-2 hover:bg-bg hover:text-ink"
      }`}
    >
      {icon}
      {children}
    </button>
  );
}

/** A square icon button. label says what it does. */
export function IconButton({
  icon,
  label,
  danger = false,
  disabled = false,
  onClick,
}: {
  icon: ReactNode;
  label: string;
  danger?: boolean;
  disabled?: boolean;
  onClick: () => void;
}) {
  return (
    <Button
      onPress={onClick}
      isDisabled={disabled}
      aria-label={label}
      render={(props) => <button {...props} title={label} />}
      className={`inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-[2px] border border-transparent text-ink-2 transition-colors disabled:pointer-events-none disabled:opacity-40 [&>svg]:h-6 [&>svg]:w-6 ${
        danger ? "hover:border-err-line hover:bg-err-bg hover:text-err" : "hover:border-line-2 hover:bg-bg hover:text-ink"
      }`}
    >
      {icon}
    </Button>
  );
}

/** The trash button at the end of a row. label says what it removes. */
export function RemoveButton({ label, disabled, onClick }: { label: string; disabled?: boolean; onClick: () => void }) {
  return <IconButton icon={<Trash2 />} label={label} danger disabled={disabled ?? false} onClick={onClick} />;
}
