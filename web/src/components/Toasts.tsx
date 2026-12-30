import { Button, Text, UNSTABLE_Toast as Toast, UNSTABLE_ToastContent as ToastContent, UNSTABLE_ToastRegion as ToastRegion } from "react-aria-components";
import { toasts } from "../lib/toasts";
import { LineSpinner } from "./Loading";
import { PixelClose as X } from "./PixelIcons";

/** The console's messages, newest first, over its panels and dialogs. */
export function Toasts() {
  return (
    <ToastRegion
      queue={toasts}
      aria-label="Messages"
      className="fixed right-5 bottom-5 z-60 flex max-xl:in-[body:has(#selection-bar)]:bottom-20 w-[min(420px,calc(100vw-40px))] flex-col-reverse gap-2 outline-none"
    >
      {({ toast }) => {
        const { text, running, action } = toast.content;
        return (
          <Toast
            toast={toast}
            className="flex items-start gap-2 rounded-[2px] border border-accent-line bg-accent-bg py-1.5 pr-1.5 pl-3.5 text-ui-meta text-ink outline-none data-focus-visible:border-accent"
          >
            {running && (
              <span className="py-1.5">
                <LineSpinner />
              </span>
            )}
            <ToastContent className="max-h-40 min-w-0 flex-1 overflow-y-auto py-1.5 break-words">
              <Text slot="title">{text}</Text>
            </ToastContent>
            {action && (
              <Button
                onPress={() => {
                  action.onPress();
                  toasts.close(toast.key);
                }}
                className="inline-flex h-8 shrink-0 cursor-pointer items-center rounded-[2px] border border-line-2 bg-bg px-3 font-medium text-ink outline-none hover:border-line-strong data-focus-visible:border-accent"
              >
                {action.label}
              </Button>
            )}
            <Button
              slot="close"
              aria-label="Dismiss"
              className="inline-flex h-8 w-8 shrink-0 cursor-pointer items-center justify-center rounded-[2px] text-ink-2 outline-none hover:bg-surface-2 hover:text-ink data-focus-visible:ring-1 data-focus-visible:ring-accent-line"
            >
              <X className="h-4 w-4" />
            </Button>
          </Toast>
        );
      }}
    </ToastRegion>
  );
}
