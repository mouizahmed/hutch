export interface DesktopNotice {
  title: string;
  body: string;
  /** The button that opens it; none when it can't be opened from here. */
  action?: string;
}

/** What to say before a box's desktop opens, if anything: a browser runs one only over HTTPS or on localhost, and a sleeping box is woken only when asked. */
export function desktopNotice(box: string, now: { secure: boolean; asleep: boolean; origin?: string | undefined; refused?: string | undefined }): DesktopNotice | null {
  const https = "The desktop needs HTTPS";
  if (now.refused) return { title: https, body: now.refused.charAt(0).toUpperCase() + now.refused.slice(1) };
  const wakes = `${box} is asleep. Opening its desktop wakes it.`;
  if (!now.secure) {
    const body = `This console was opened over plain HTTP, where a browser won't run a desktop. This machine also has an HTTPS address: ${now.origin ?? ""}`;
    return { title: https, body: now.asleep ? `${body}. ${wakes}` : body, action: "Open over HTTPS" };
  }
  return now.asleep ? { title: "Wake the box?", body: wakes, action: "Wake and open" } : null;
}
