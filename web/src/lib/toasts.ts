import { UNSTABLE_ToastQueue as ToastQueue } from "react-aria-components";
import { assetsOf } from "./update";

export interface Message {
  text: string;
  /** Work still under way: it stays until that ends. */
  running?: boolean;
  action?: { label: string; onPress: () => void } | undefined;
}

export const toasts = new ToastQueue<Message>({ maxVisibleToasts: 4 });

export const notify = (text: string, ms = 5000) => void toasts.add({ text }, { timeout: ms });

// The build this tab runs, read before anything adds to the page.
let known = assetsOf(document.documentElement.outerHTML);
let updateToast: string | undefined;

/** Offers a reload when hutchd serves another build of the console than this tab runs. Dismissed, it's offered again for the next one. */
export async function offerUpdate() {
  const html = await fetch("/", { cache: "no-store" }).then((r) => (r.ok ? r.text() : ""), () => "");
  const served = assetsOf(html);
  if (!served || served === known) return;
  known = served;
  if (updateToast) toasts.close(updateToast);
  updateToast = toasts.add({
    text: "Hutch was updated. Reload to use the new console.",
    action: { label: "Reload", onPress: () => window.location.reload() },
  });
}
