
/**
 * Where this browser stands: ok, or why it can't subscribe. insecure: the page
 * isn't a secure context (HTTPS, or localhost), which service workers need.
 * ios-install: iOS and iPadOS give Web Push only to a site added to the Home
 * Screen and opened from there. unsupported: no service worker or Push API.
 */
export type PushSupport = "ok" | "insecure" | "ios-install" | "unsupported";

export interface PushEnv {
  secure: boolean;
  serviceWorker: boolean;
  pushManager: boolean;
  ios: boolean;
  standalone: boolean;
}

export function pushSupport(env: PushEnv): PushSupport {
  if (!env.secure) return "insecure";
  if (env.ios && !env.standalone) return "ios-install";
  if (!env.serviceWorker || !env.pushManager) return "unsupported";
  return "ok";
}

/** An iPhone or iPad; iPadOS says it's a Mac, with touch. */
export function isIOS(ua: string, maxTouchPoints: number): boolean {
  return /iPhone|iPad|iPod/.test(ua) || (/Macintosh/.test(ua) && maxTouchPoints > 1);
}

export function browserPushEnv(): PushEnv {
  const nav = navigator as Navigator & { standalone?: boolean };
  return {
    secure: window.isSecureContext,
    serviceWorker: "serviceWorker" in navigator,
    pushManager: "PushManager" in window,
    ios: isIOS(navigator.userAgent, navigator.maxTouchPoints),
    standalone: window.matchMedia("(display-mode: standalone)").matches || nav.standalone === true,
  };
}

/** A name for a browser from its user agent, like "Safari on iPhone". */
export function deviceName(ua: string, maxTouchPoints = 0): string {
  let os = "Browser";
  if (/iPhone/.test(ua)) os = "iPhone";
  else if (/iPad/.test(ua) || (/Macintosh/.test(ua) && maxTouchPoints > 1)) os = "iPad";
  else if (/Android/.test(ua)) os = "Android";
  else if (/Macintosh|Mac OS X/.test(ua)) os = "Mac";
  else if (/Windows/.test(ua)) os = "Windows";
  else if (/CrOS/.test(ua)) os = "ChromeOS";
  else if (/Linux/.test(ua)) os = "Linux";
  let browser = "";
  if (/Edg\//.test(ua)) browser = "Edge";
  else if (/Firefox\/|FxiOS\//.test(ua)) browser = "Firefox";
  else if (/Chrome\/|CriOS\//.test(ua)) browser = "Chrome";
  else if (/Safari\//.test(ua)) browser = "Safari";
  return browser ? `${browser} on ${os}` : os;
}

export function b64urlToBytes(s: string): Uint8Array<ArrayBuffer> {
  const b64 = s.replace(/-/g, "+").replace(/_/g, "/").padEnd(Math.ceil(s.length / 4) * 4, "=");
  const bin = atob(b64);
  const out = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
  return out;
}

/** The ID hutchd gives the device subscribed at endpoint: push_ and 16 hex digits of its SHA-256. */
export async function pushDeviceId(endpoint: string): Promise<string> {
  const sum = new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(endpoint)));
  return "push_" + Array.from(sum.slice(0, 8), (b) => b.toString(16).padStart(2, "0")).join("");
}

/** Registers the service worker, where the browser has them and the page is a secure context. */
export async function registerServiceWorker(): Promise<ServiceWorkerRegistration | null> {
  if (!window.isSecureContext || !("serviceWorker" in navigator)) return null;
  return navigator.serviceWorker.register("/sw.js", { scope: "/" });
}

export async function currentSubscription(): Promise<PushSubscription | null> {
  if (!window.isSecureContext || !("serviceWorker" in navigator)) return null;
  const reg = await navigator.serviceWorker.getRegistration("/");
  return reg ? reg.pushManager.getSubscription() : null;
}

function sameKey(a: ArrayBuffer | null, b: Uint8Array): boolean {
  if (!a || a.byteLength !== b.length) return false;
  const x = new Uint8Array(a);
  return x.every((v, i) => v === b[i]);
}

/** Why the browser wouldn't subscribe. An AbortError is its own push service failing: Brave has it off until it's allowed. */
export function subscribeProblem(err: unknown, brave: boolean): unknown {
  if (!(err instanceof Error) || err.name !== "AbortError") return err;
  return new Error(
    brave
      ? 'Brave has push messages off. Turn on "Use Google services for push messaging" in brave://settings/privacy, restart Brave, then try again.'
      : "This browser couldn't reach its push service. Some Chromium builds, VPNs and firewalls block it; try again, or use another browser.",
  );
}

/**
 * Asks for permission and subscribes this browser with the machine's VAPID
 * key. Call it straight from a tap: Safari asks only then.
 */
export async function subscribeDevice(publicKey: string): Promise<{ endpoint: string; p256dh: string; auth: string }> {
  const perm = await Notification.requestPermission();
  if (perm !== "granted") {
    throw new Error(
      perm === "denied"
        ? "Notifications are blocked for this site; allow them in the browser's site settings, then try again."
        : "Notifications weren't allowed.",
    );
  }
  await registerServiceWorker();
  const reg = await navigator.serviceWorker.ready;
  const key = b64urlToBytes(publicKey);
  let sub = await reg.pushManager.getSubscription();
  if (sub && !sameKey(sub.options.applicationServerKey, key)) {
    // Subscribed with another machine's key: start over with this one.
    await sub.unsubscribe();
    sub = null;
  }
  try {
    sub ??= await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
  } catch (err) {
    throw subscribeProblem(err, "brave" in navigator);
  }
  const json = sub.toJSON();
  const p256dh = json.keys?.["p256dh"];
  const auth = json.keys?.["auth"];
  if (!json.endpoint || !p256dh || !auth) throw new Error("The browser gave a subscription without its keys.");
  return { endpoint: json.endpoint, p256dh, auth };
}
