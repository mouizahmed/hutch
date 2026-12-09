// copyText writes text to the clipboard. navigator.clipboard exists only in
// secure contexts (HTTPS or localhost), so the console served over plain HTTP
// falls back to a hidden textarea and execCommand("copy").
export async function copyText(text: string): Promise<void> {
  // Optional: browsers outside secure contexts leave navigator.clipboard undefined.
  const clipboard: Clipboard | undefined = window.isSecureContext ? navigator.clipboard : undefined;
  if (clipboard) {
    await clipboard.writeText(text);
    return;
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.setAttribute("readonly", "");
  ta.style.position = "fixed";
  ta.style.top = "0";
  ta.style.left = "0";
  ta.style.opacity = "0";
  document.body.appendChild(ta);
  ta.select();
  try {
    // The console is often served over plain HTTP, where navigator.clipboard
    // doesn't exist; this deprecated call is the only copy that works there.
    // eslint-disable-next-line @typescript-eslint/no-deprecated
    if (!document.execCommand("copy")) throw new Error("Copy failed");
  } finally {
    ta.remove();
  }
}
