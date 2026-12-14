import { useEffect, useState } from "react";
import { api, APIError, errText, type PushDevice } from "../lib/api";
import { useLoad } from "../lib/hooks";
import {
  browserPushEnv,
  currentSubscription,
  deviceName,
  pushDeviceId,
  pushSupport,
  subscribeDevice,
} from "../lib/push";

const button =
  "h-10 rounded-[2px] border border-line-2 px-4 text-[12.5px] text-ink hover:border-line-strong hover:bg-surface-2 disabled:opacity-40";

function when(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleString() : "never";
}

/**
 * Web Push, in the Notifications section of the Config page: subscribe or
 * unsubscribe this device, and the devices subscribed. Attention and finished
 * alerts, and Send test, go to every one of them.
 */
export function PushDevices({ onNotify, refresh }: { onNotify: (msg: string) => void; refresh: number }) {
  const [load, reload] = useLoad(() => api.getPush(), [refresh], "Failed to read the push devices");
  const info = load.data;
  const [support] = useState(() => pushSupport(browserPushEnv()));
  const [thisId, setThisId] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  // Which listed device, if any, is this browser.
  useEffect(() => {
    if (support !== "ok") return;
    let live = true;
    void currentSubscription()
      .then(async (sub) => (sub ? pushDeviceId(sub.endpoint) : null))
      .then((id) => live && setThisId(id))
      .catch(() => undefined);
    return () => {
      live = false;
    };
  }, [support]);

  const devices: PushDevice[] = info?.devices ?? [];
  const subscribedHere = thisId !== null && devices.some((d) => d.id === thisId);

  const enable = async () => {
    if (!info) return;
    setBusy(true);
    setError(null);
    try {
      const sub = await subscribeDevice(info.public_key);
      const dev = await api.subscribePush({
        name: deviceName(navigator.userAgent, navigator.maxTouchPoints),
        endpoint: sub.endpoint,
        keys: { p256dh: sub.p256dh, auth: sub.auth },
      });
      setThisId(dev.id);
      onNotify(`Notifications on for ${dev.name}`);
      void reload();
    } catch (err) {
      setError(errText(err, "Failed to turn on notifications for this device"));
    } finally {
      setBusy(false);
    }
  };

  const remove = async (id: string) => {
    setBusy(true);
    setError(null);
    try {
      if (id === thisId) {
        const sub = await currentSubscription();
        await sub?.unsubscribe();
        setThisId(null);
      }
      await api.unsubscribePush(id).catch((err: unknown) => {
        // Already gone is what we wanted.
        if (!(err instanceof APIError && err.status === 404)) throw err;
      });
      void reload();
    } catch (err) {
      setError(errText(err, "Failed to stop notifications"));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="mt-4 border-t border-line pt-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0">
          <h3 className="text-[13.5px] font-medium">Push to your devices</h3>
          <p className="mt-0.5 text-[12.5px] text-ink-2">
            When an agent wants you or finishes, every device here gets a notification, even with the console closed.
            Tapping it opens the box.
          </p>
        </div>
        {support === "ok" &&
          (subscribedHere && thisId ? (
            <button type="button" disabled={busy} onClick={() => void remove(thisId)} className={button}>
              {busy ? "Working..." : "Stop notifying this device"}
            </button>
          ) : (
            <button type="button" disabled={busy || !info} onClick={() => void enable()} className={button}>
              {busy ? "Working..." : "Notify this device"}
            </button>
          ))}
      </div>

      {support === "insecure" && (
        <div className="mt-3 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12px] text-ink-2">
          Browsers allow notifications only on HTTPS pages (or localhost). To get them on a phone, open the console over
          HTTPS: turn on HTTPS certificates for your tailnet so the lead&apos;s Tailscale node serves{" "}
          <code className="font-mono text-ink">https://hutch-&lt;machine&gt;.&lt;tailnet&gt;.ts.net/</code>, or put
          the console behind a reverse proxy with a certificate.
        </div>
      )}
      {support === "ios-install" && (
        <div className="mt-3 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12px] text-ink-2">
          On iPhone and iPad, notifications work only from the Home Screen app: tap Share, then Add to Home Screen,
          open Hutch from there, and come back to this page.
        </div>
      )}
      {support === "unsupported" && (
        <div className="mt-3 rounded-[2px] border border-line-2 bg-surface-2 px-3.5 py-2.5 text-[12px] text-ink-2">
          This browser doesn&apos;t support push notifications.
        </div>
      )}
      {(error ?? (load.status === "error" ? load.error : null)) && (
        <div className="mt-3 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-[12px] text-err">
          {error ?? (load.status === "error" ? load.error : null)}
        </div>
      )}

      {devices.length > 0 && (
        <ul className="mt-3 divide-y divide-line rounded-[2px] border border-line">
          {devices.map((d) => (
            <li key={d.id} className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5">
              <div className="min-w-0 text-[12.5px]">
                <div className="text-ink">
                  {d.name}
                  {d.id === thisId && <span className="ml-2 text-[11.5px] text-ink-3">(this device)</span>}
                </div>
                <div className="mt-0.5 font-mono text-[11.5px] text-ink-3">
                  {d.service} · last push {when(d.last_at)}
                </div>
                {d.last_error && <div className="mt-0.5 break-words text-[11.5px] text-err">{d.last_error}</div>}
              </div>
              <button
                type="button"
                disabled={busy}
                aria-label={`Stop notifying ${d.name}`}
                onClick={() => void remove(d.id)}
                className="h-9 rounded-[2px] border border-line-2 px-3 text-[12.5px] text-ink-2 hover:border-line-strong hover:bg-surface-2 disabled:opacity-40"
              >
                Remove
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}
