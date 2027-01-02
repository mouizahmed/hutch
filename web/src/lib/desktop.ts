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

/** Runs one request at a time, the next `every` ms after the last ended, until stopped. */
export function poll(request: (signal: AbortSignal) => Promise<unknown>, every: number): () => void {
  const stopped = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const next = async () => {
    try {
      await request(stopped.signal);
    } finally {
      if (!stopped.signal.aborted) timer = setTimeout(() => void next(), every);
    }
  };
  void next();
  return () => {
    stopped.abort();
    clearTimeout(timer);
  };
}

/** Runs start while el is in view on a page that shows, and stops what it started when either ends. */
export function whileSeen(el: Element, start: () => () => void): () => void {
  let inView = false;
  let stop: (() => void) | undefined;
  const look = () => {
    if (inView && document.visibilityState === "visible") stop ??= start();
    else {
      stop?.();
      stop = undefined;
    }
  };
  const observer = new IntersectionObserver((entries) => {
    inView = !!entries.at(-1)?.isIntersecting;
    look();
  });
  observer.observe(el);
  document.addEventListener("visibilitychange", look);
  return () => {
    observer.disconnect();
    document.removeEventListener("visibilitychange", look);
    stop?.();
  };
}
