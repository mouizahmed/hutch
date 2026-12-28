import { UNSTABLE_ToastQueue as ToastQueue } from "react-aria-components";

export interface Message {
  text: string;
  /** Work still under way: it stays until that ends. */
  running?: boolean;
  action?: { label: string; onPress: () => void } | undefined;
}

export const toasts = new ToastQueue<Message>({ maxVisibleToasts: 4 });

export const notify = (text: string, ms = 5000) => void toasts.add({ text }, { timeout: ms });
