import { useState } from "react";
import { Button } from "react-aria-components";
import { api, APIError, type Box, errText } from "../lib/api";
import { desktopNotice, type DesktopNotice } from "../lib/desktop";
import { ModalFrame } from "./Modals";
import { PixelMonitor as Monitor } from "./PixelIcons";

/** Opens a box's desktop in its own tab, or says what stands in the way. */
export function DesktopButton({ box, onNotify }: { box: Box; onNotify: (msg: string) => void }) {
  const [notice, setNotice] = useState<DesktopNotice | null>(null);

  const open = async (confirmed: boolean) => {
    setNotice(null);
    const now = { secure: window.isSecureContext, asleep: box.state !== "running" };
    try {
      const link = await api.desktopLink(box.id);
      if (link.note) onNotify(link.note);
      const ask = confirmed ? null : desktopNotice(box.id, { ...now, origin: link.preview_origin });
      if (ask) {
        setNotice(ask);
        return;
      }
      window.open(link.url, "_blank", "noopener");
    } catch (err) {
      if (err instanceof APIError && err.code === "needs_https") setNotice(desktopNotice(box.id, { ...now, refused: err.message }));
      else onNotify(errText(err, "Failed to open the desktop"));
    }
  };

  return (
    <>
      <Button
        isDisabled={box.creating === "setup" || box.inbound === "locked"}
        onPress={() => void open(false)}
        className="inline-flex ui-button-secondary items-center gap-2 px-4 leading-none disabled:opacity-40"
      >
        <Monitor className="h-5 w-5 shrink-0" />
        Desktop
      </Button>
      {notice && (
        <ModalFrame title={notice.title} onClose={() => setNotice(null)}>
          <p className="text-ui-body break-words text-ink-2">{notice.body}</p>
          <div className="mt-5 flex justify-end gap-2">
            <Button onPress={() => setNotice(null)} className="ui-button-secondary px-4">
              {notice.action ? "Cancel" : "Close"}
            </Button>
            {notice.action && (
              <Button onPress={() => void open(true)} className="ui-button-primary px-4">
                {notice.action}
              </Button>
            )}
          </div>
        </ModalFrame>
      )}
    </>
  );
}
