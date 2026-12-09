import { PixelChevronDown as ChevronDown } from "./PixelIcons";

export interface PixelSelectOption<T extends string = string> {
  value: T;
  label: string;
  disabled?: boolean | undefined;
}

/**
 * The console's dropdown: a bordered box with an optional pixel icon, the
 * value, and a pixel chevron. A native <select> underneath, so phones get their
 * own picker and keyboards work as usual.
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
  return (
    <div className={`relative w-full ${className}`}>
      {icon && (
        <span className="pointer-events-none absolute inset-y-0 left-2.5 flex items-center text-ink-2 [&>svg]:h-4.5 [&>svg]:w-4.5">
          {icon}
        </span>
      )}
      <select
        aria-label={ariaLabel}
        value={value}
        onChange={(e) => {
          // The chosen option, so onChange gets its typed value back.
          const o = options.find((o) => o.value === e.target.value);
          if (o) onChange(o.value);
        }}
        className={`h-11 w-full cursor-pointer appearance-none truncate rounded-[2px] text-[14px] border border-line-2 bg-bg pr-9 text-ink hover:border-line-strong focus:border-accent-line focus:outline-none ${
          icon ? "pl-9" : "pl-3"
        } ${mono ? "font-mono" : ""}`}
      >
        {options.map((o) => (
          <option key={o.value} value={o.value} disabled={o.disabled}>
            {o.label}
          </option>
        ))}
      </select>
      <ChevronDown className="pointer-events-none absolute top-1/2 right-2.5 h-4.5 w-4.5 -translate-y-1/2 text-ink-2" />
    </div>
  );
}
