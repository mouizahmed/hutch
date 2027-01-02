/** What the server accepts in one raw upload, and with one prompt. */
export const maxUploadBytes = 32 * 1024 * 1024;
export const maxAttachments = 10;

export interface Attachment {
  id: string;
  name: string;
  state: "uploading" | "ready" | "failed";
  /** Where it goes in the box: outside the repository, in a folder of its own. */
  path: string;
  /** A small picture of an image, as a data URL. */
  thumb?: string;
  error?: string;
}

export function newAttachment(name: string): Attachment {
  // crypto.randomUUID needs HTTPS, which a console on a tailnet may not have.
  const id = Array.from(crypto.getRandomValues(new Uint8Array(12)), (b) => b.toString(16).padStart(2, "0")).join("");
  const file = name.replace(/[/\\\p{Cc}]/gu, "_");
  return { id, name, state: "uploading", path: `/home/dev/.hutch/attachments/${id}/${/^\.{0,2}$/.test(file) ? "file" : file}` };
}

/** Whether a paste is its text: Office puts a picture of the text beside it. Copied files come with at most their names. */
export const pastesText = (types: readonly string[]) => !types.includes("Files") || (types.includes("text/plain") && types.includes("text/html"));

/** Why a prompt with these can't run yet, or "". */
export function attachmentsBlock(list: Attachment[]): string {
  if (list.some((a) => a.state === "failed")) return "Remove the file that failed to run this.";
  if (list.some((a) => a.state === "uploading")) return "Uploading. You can run this when it's done.";
  return "";
}

export const fileName = (path: string) => path.slice(path.lastIndexOf("/") + 1);
