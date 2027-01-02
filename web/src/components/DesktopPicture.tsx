import { useEffect, useRef, useState } from "react";
import { Button } from "react-aria-components";
import { api, type Box, errText } from "../lib/api";
import { poll, whileSeen } from "../lib/desktop";
import { useOpenDesktop } from "./DesktopButton";

/** The box's screen, refreshed while someone can see it. */
export function DesktopPicture({ box, canOpen, onNotify }: { box: Box; canOpen: boolean; onNotify: (msg: string) => void }) {
  const [open, dialog] = useOpenDesktop(onNotify);
  const frame = useRef<HTMLDivElement>(null);
  const canvas = useRef<HTMLCanvasElement>(null);
  const [shot, setShot] = useState<ImageBitmap | null>(null);
  // Kept while the box sleeps, so nothing below moves.
  const [shape, setShape] = useState(16 / 10);
  const [failed, setFailed] = useState({ times: 0, why: "" });
  const awake = box.state === "running";

  useEffect(() => {
    const el = frame.current;
    if (!awake || !el) {
      setShot(null);
      setFailed({ times: 0, why: "" });
      return;
    }
    const picture = async (signal: AbortSignal) => {
      try {
        const size = Math.ceil(Math.max(el.clientWidth, el.clientHeight) * window.devicePixelRatio);
        const next = await createImageBitmap(await api.desktopScreenshot(box.id, size, signal));
        if (signal.aborted) return next.close();
        setShot(next);
        setShape(next.width / next.height);
        setFailed({ times: 0, why: "" });
      } catch (err) {
        if (!signal.aborted) setFailed((f) => ({ times: f.times + 1, why: errText(err) }));
      }
    };
    return whileSeen(el, () => poll(picture, 3000));
  }, [awake, box.id]);

  useEffect(() => {
    const el = canvas.current;
    if (!shot || !el) return;
    el.width = shot.width;
    el.height = shot.height;
    el.getContext("2d")?.drawImage(shot, 0, 0);
  }, [shot, canOpen]);
  useEffect(() => () => shot?.close(), [shot]);

  const picture = <canvas ref={canvas} role="img" aria-label={`Screen of ${box.id}'s desktop${canOpen ? ", opens it" : ""}`} className="h-full w-full" />;
  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <h2 className="text-ui-section font-medium text-ink">Desktop</h2>
      </div>
      <div className="p-5">
        <div ref={frame} style={{ aspectRatio: shape, maxWidth: 480 * shape }} className="mx-auto flex w-full items-center justify-center bg-bg">
          {!shot ? (
            <p className="px-3 text-center text-ui-body text-ink-3">
              {!awake ? `The box is ${box.state}.` : failed.times < 3 ? "Loading the screen..." : "No picture."}
            </p>
          ) : canOpen ? (
            <Button onPress={() => void open(box)} className="block h-full w-full cursor-pointer data-focus-visible:outline-2 data-focus-visible:outline-accent">
              {picture}
            </Button>
          ) : (
            picture
          )}
        </div>
        {awake && failed.times >= 3 && (
          <p role="status" className="mt-2 text-ui-meta break-words text-warn">
            {shot ? "This picture is old. " : ""}
            {failed.why}
          </p>
        )}
      </div>
      {dialog}
    </div>
  );
}
