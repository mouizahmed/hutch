import {
  Button,
  Text,
  UNSTABLE_Toast as Toast,
  UNSTABLE_ToastContent as ToastContent,
  UNSTABLE_ToastQueue as ToastQueue,
  UNSTABLE_ToastRegion as ToastRegion,
} from "react-aria-components";
import { PixelClose as X } from "./PixelIcons";

/** The console's messages, newest first, over its panels and dialogs. */
export function Toasts({ queue }: { queue: ToastQueue<string> }) {
  return (
    <ToastRegion
      queue={queue}
      aria-label="Messages"
      className="fixed right-5 bottom-5 z-60 flex w-[min(420px,calc(100vw-40px))] flex-col-reverse gap-2 outline-none"
    >
      {({ toast }) => (
        <Toast
          toast={toast}
          className="flex items-start gap-2 rounded-[2px] border border-accent-line bg-accent-bg py-1.5 pr-1.5 pl-3.5 text-ui-meta text-ink outline-none data-focus-visible:border-accent"
        >
          <ToastContent className="min-w-0 flex-1 py-1.5 break-words">
            <Text slot="title">{toast.content}</Text>
          </ToastContent>
          <Button
            slot="close"
            aria-label="Dismiss"
            className="inline-flex h-8 w-8 shrink-0 cursor-pointer items-center justify-center rounded-[2px] text-ink-2 outline-none hover:bg-surface-2 hover:text-ink data-focus-visible:ring-1 data-focus-visible:ring-accent-line"
          >
            <X className="h-4 w-4" />
          </Button>
        </Toast>
      )}
    </ToastRegion>
  );
}
