import { useState } from "react";
import { Input, SearchField } from "react-aria-components";
import { SkeletonField } from "./Loading";
import { PixelSearch as Search } from "./PixelIcons";
import { PixelSelect, type PixelSelectOption } from "./PixelSelect";

/** A list's search, beside its filters. Escape clears it. */
export function SearchInput({ label, value, onChange }: { label: string; value: string; onChange: (value: string) => void }) {
  return (
    <SearchField aria-label={label} value={value} onChange={onChange} className="relative min-w-0 lg:w-[240px]">
      <Search className="pointer-events-none absolute top-1/2 left-3 h-5 w-5 -translate-y-1/2 text-ink-3" />
      <Input placeholder="Search" className="ui-input w-full pl-10 [&::-webkit-search-cancel-button]:hidden" />
    </SearchField>
  );
}

/** One of a list's filters, hidden while there's nothing to tell apart. "" is everything. */
export function useFilter(all: string, options: PixelSelectOption[], loading = false) {
  const [picked, setPicked] = useState("");
  const show = options.length > 1;
  // A choice that's gone, like a deleted profile, shows everything.
  const value = show && options.some((o) => o.value === picked) ? picked : "";
  const select = loading ? (
    <SkeletonField className="min-w-0 lg:w-[200px]" />
  ) : show && (
    <div className="min-w-0 lg:w-[200px]">
      <PixelSelect ariaLabel={`Filter: ${all}`} value={value} onChange={setPicked} options={[{ value: "", label: all }, ...options]} />
    </div>
  );
  return [value, select] as const;
}
