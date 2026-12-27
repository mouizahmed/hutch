import { useState } from "react";
import { PixelSelect, type PixelSelectOption } from "./PixelSelect";

/** One of a list's filters, hidden while there's nothing to tell apart. "" is everything. */
export function useFilter(all: string, options: PixelSelectOption[]) {
  const [picked, setPicked] = useState("");
  const show = options.length > 1;
  // A choice that's gone, like a deleted profile, shows everything.
  const value = show && options.some((o) => o.value === picked) ? picked : "";
  const select = show && (
    <div className="min-w-0 lg:w-[200px]">
      <PixelSelect ariaLabel={`Filter: ${all}`} value={value} onChange={setPicked} options={[{ value: "", label: all }, ...options]} />
    </div>
  );
  return [value, select] as const;
}
