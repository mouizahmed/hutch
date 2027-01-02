import { useState } from "react";
import { PixelClose as X, PixelFile as FileIcon } from "./PixelIcons";
import { Spinner } from "./Loading";
import { api, type Box, errText } from "../lib/api";
import { type Attachment, maxAttachments, maxUploadBytes, newAttachment } from "../lib/attachments";

/** The files attached to the prompt being written for box. Each is uploaded as it's added. */
export function useAttachments(box: Box, onWoken: () => void) {
  const [list, setList] = useState<Attachment[]>([]);
  const [refused, setRefused] = useState("");

  const upload = async (a: Attachment, file: File) => {
    const set = (more: Partial<Attachment>) => setList((now) => now.map((x) => (x.id === a.id ? { ...x, ...more } : x)));
    try {
      if (file.size > maxUploadBytes) throw new Error("Over 32 MiB. Use hutch cp.");
      await file.slice(0, 1).arrayBuffer().catch(() => {
        throw new Error("A folder, or a file that can't be read.");
      });
      void thumbnail(file).then((thumb) => set({ thumb }), () => undefined);
      const asleep = box.state !== "running";
      await api.uploadFile(box.id, a.path, file, asleep);
      set({ state: "ready" });
      if (asleep) onWoken();
    } catch (err) {
      set({ state: "failed", error: errText(err, "Upload failed") });
    }
  };

  const add = (files: File[]) => {
    const room = files.slice(0, maxAttachments - list.length);
    setRefused(room.length < files.length ? `A prompt takes at most ${maxAttachments} files.` : "");
    const added = room.map((file) => ({ a: newAttachment(file.name), file }));
    setList((now) => [...now, ...added.map(({ a }) => a)]);
    for (const { a, file } of added) void upload(a, file);
  };
  const remove = (id: string) => {
    setRefused("");
    setList((now) => now.filter((a) => a.id !== id));
  };
  return { list, refused, add, remove, clear: () => setList([]) };
}

/** Rejects for what the browser can't draw. A data URL, since the page's policy allows no blob. */
async function thumbnail(file: File): Promise<string> {
  if (!file.type.startsWith("image/")) throw new Error("not an image");
  const image = await createImageBitmap(file, { resizeHeight: 72 });
  const canvas = document.createElement("canvas");
  canvas.width = image.width;
  canvas.height = image.height;
  canvas.getContext("2d")?.drawImage(image, 0, 0);
  return canvas.toDataURL();
}

export function AttachmentChips({ list, onRemove }: { list: Attachment[]; onRemove: (id: string) => void }) {
  return (
    <ul aria-label="Attached files" className="flex max-h-[40vh] flex-wrap gap-1.5 overflow-auto">
      {list.map((a) => (
        <li
          key={a.id}
          className={`flex h-11 max-w-full min-w-0 items-center gap-2 rounded-[2px] border pl-1.5 text-ui-meta ${a.state === "failed" ? "border-err-line bg-err-bg text-err" : "border-line bg-bg text-ink-2"}`}
        >
          {a.thumb ? <img src={a.thumb} alt="" className="h-8 w-8 shrink-0 rounded-[2px] object-cover" /> : <FileIcon className="h-5 w-5" />}
          <span className="min-w-0">
            <span title={a.name} className="block max-w-[200px] truncate font-mono">
              {a.name}
            </span>
            {a.error && <span className="block text-ui-caption">{a.error}</span>}
          </span>
          {a.state === "uploading" && <Spinner className="text-accent" />}
          <button type="button" aria-label={`Remove ${a.name}`} title="Remove" onClick={() => onRemove(a.id)} className="inline-flex h-full w-9 shrink-0 items-center justify-center hover:text-err">
            <X className="h-4 w-4" />
          </button>
        </li>
      ))}
    </ul>
  );
}
