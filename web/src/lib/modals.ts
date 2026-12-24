/** The open modals' close functions, newest last. Escape closes only the newest. */
const open: (() => void)[] = [];

/** openModal registers a modal as open and returns the call that unregisters it. */
export function openModal(close: () => void): () => void {
  open.push(close);
  return () => {
    const i = open.lastIndexOf(close);
    if (i >= 0) open.splice(i, 1);
  };
}

/** modalKeyDown closes the newest modal on Escape, and keeps the key from other
 * handlers (a drawer underneath, the page's shortcuts). Escape in an open list
 * or menu, or the text box of one, is left to it, to close just that. */
export function modalKeyDown(
  e: Pick<KeyboardEvent, "key" | "stopPropagation" | "preventDefault"> & { target?: EventTarget | null },
): void {
  const close = open.at(-1);
  if (e.key !== "Escape" || !close) return;
  if (typeof Element !== "undefined" && e.target instanceof Element && e.target.closest('[role="listbox"], [role="menu"], [role="combobox"][aria-expanded="true"]')) return;
  e.preventDefault();
  e.stopPropagation();
  close();
}
