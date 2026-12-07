// copyText writes text to the clipboard. navigator.clipboard exists only in
// secure contexts (HTTPS or localhost), so the console served over plain HTTP
// falls back to a hidden textarea and execCommand("copy").
export async function copyText(text: string): Promise<void> {
  if (window.isSecureContext && navigator.clipboard) {
    await navigator.clipboard.writeText(text);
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
    if (!document.execCommand("copy")) throw new Error("Copy failed");
  } finally {
    ta.remove();
  }
}
