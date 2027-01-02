import { useState } from "react";
import { Button } from "react-aria-components";
import { api, APIError, type Box, errText } from "../lib/api";
import { desktopNotice, type DesktopNotice } from "../lib/desktop";
import { ModalFrame } from "./Modals";
import { PixelMonitor as Monitor } from "./PixelIcons";

/** Opens a box's desktop in its own tab, or says what stands in the way, in the dialog it returns. */
export function useOpenDesktop(onNotify: (msg: string) => void) {
  const [asked, setAsked] = useState<{ box: Box; notice: DesktopNotice } | null>(null);

  const open = async (box: Box, confirmed = false) => {
    const ask = (notice: DesktopNotice | null) => setAsked(notice && { box, notice });
    ask(null);
    const now = { secure: window.isSecureContext, asleep: box.state !== "running" };
    try {
      const link = await api.desktopLink(box.id);
      if (link.note) onNotify(link.note);
      const notice = confirmed ? null : desktopNotice(box.id, { ...now, origin: link.preview_origin });
      if (notice) ask(notice);
      else window.open(link.url, "_blank", "noopener");
    } catch (err) {
      if (err instanceof APIError && err.code === "needs_https") ask(desktopNotice(box.id, { ...now, refused: err.message }));
      else onNotify(errText(err, "Failed to open the desktop"));
    }
  };

  const dialog = asked && (
    <ModalFrame title={asked.notice.title} onClose={() => setAsked(null)}>
      <p className="text-ui-body break-words text-ink-2">{asked.notice.body}</p>
      <div className="mt-5 flex justify-end gap-2">
        <Button onPress={() => setAsked(null)} className="ui-button-secondary px-4">
          {asked.notice.action ? "Cancel" : "Close"}
        </Button>
        {asked.notice.action && (
          <Button onPress={() => void open(asked.box, true)} className="ui-button-primary px-4">
            {asked.notice.action}
          </Button>
        )}
      </div>
    </ModalFrame>
  );
  return [open, dialog] as const;
}

export function DesktopButton({ box, onNotify }: { box: Box; onNotify: (msg: string) => void }) {
  const [open, dialog] = useOpenDesktop(onNotify);
  return (
    <>
      <Button
        isDisabled={box.creating === "setup" || box.inbound === "locked"}
        onPress={() => void open(box)}
        render={(props) => <button {...props} title={box.desktop_in_use ? "Desktop in use" : undefined} />}
        className="relative inline-flex ui-button-secondary items-center gap-2 px-4 leading-none disabled:opacity-40"
      >
        <Monitor className="h-5 w-5 shrink-0" />
        Desktop
        {box.desktop_in_use && (
          <>
            <span className="absolute top-1.5 right-1.5 h-2 w-2 rounded-full bg-ok-dot" aria-hidden />
            <span className="sr-only">in use</span>
          </>
        )}
      </Button>
      {dialog}
    </>
  );
}
