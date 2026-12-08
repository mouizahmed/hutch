import { PixelChevronDown as ChevronDown } from "./PixelIcons";

export interface PixelSelectOption {
  value: string;
  label: string;
  disabled?: boolean;
}

/**
 * The console's dropdown: a bordered box with an optional pixel icon, the
 * value, and a pixel chevron. A native <select> underneath, so phones get their
 * own picker and keyboards work as usual.
 */
export function PixelSelect({
  value,
  onChange,
  options,
  icon,
  size = "md",
  mono = true,
  ariaLabel,
  className = "",
}: {
  value: string;
  onChange: (value: string) => void;
  options: PixelSelectOption[];
  icon?: React.ReactNode;
  size?: "sm" | "md";
  mono?: boolean;
  ariaLabel?: string;
  className?: string;
}) {
  const h = size === "sm" ? "h-8 text-[12.5px]" : "h-9 text-[13px]";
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
        onChange={(e) => onChange(e.target.value)}
        className={`${h} w-full cursor-pointer appearance-none truncate rounded-[2px] border border-line-2 bg-bg pr-9 text-ink hover:border-line-strong focus:border-accent-line focus:outline-none ${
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
