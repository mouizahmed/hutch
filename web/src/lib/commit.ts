/** A commit's message as git keeps it: the summary, a blank line and the description. */
export const joinMessage = (summary: string, description: string) => [summary.trim(), description.trim()].filter(Boolean).join("\n\n");

/** The summary and description of a commit's message. */
export function splitMessage(message: string): { summary: string; description: string } {
  const [summary = "", ...rest] = message.trim().split("\n");
  return { summary, description: rest.join("\n").trim() };
}
