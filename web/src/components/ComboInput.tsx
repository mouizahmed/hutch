import { useContext, useEffect, useRef } from "react";
import { ComboBoxStateContext, Input } from "react-aria-components";

/**
 * A ComboBox's text box. react-aria opens the list when the box is focused, not
 * when it's clicked again, and closes it when a value arrives from outside; this
 * opens it on every click, and again if the options load under the cursor.
 */
export function ComboInput({
  loaded = true,
  placeholder,
  className,
}: {
  loaded?: boolean;
  placeholder: string;
  className: string;
}) {
  const state = useContext(ComboBoxStateContext);
  const input = useRef<HTMLInputElement>(null);
  const open = useRef<() => void>(() => undefined);
  useEffect(() => {
    open.current = () => {
      if (state && !state.isOpen) state.open(null, "manual");
    };
  });
  const wasLoaded = useRef(loaded);
  useEffect(() => {
    if (!loaded || wasLoaded.current) return;
    wasLoaded.current = true;
    if (document.activeElement !== input.current) return;
    // After the ComboBox's own effects, which close the list for the new value.
    const frame = requestAnimationFrame(() => open.current());
    return () => cancelAnimationFrame(frame);
  }, [loaded]);
  return <Input ref={input} placeholder={placeholder} onClick={() => open.current()} className={className} />;
}
