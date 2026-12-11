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
 * handlers (a drawer underneath, the page's shortcuts). */
export function modalKeyDown(e: Pick<KeyboardEvent, "key" | "stopPropagation" | "preventDefault">): void {
  const close = open.at(-1);
  if (e.key !== "Escape" || !close) return;
  e.preventDefault();
  e.stopPropagation();
  close();
}
