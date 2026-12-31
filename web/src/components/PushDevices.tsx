import { useEffect, useState, type ReactNode } from "react";
import { Button, Cell } from "react-aria-components";
import { api, APIError, errText, type PushDevice } from "../lib/api";
import { useLoad } from "../lib/hooks";
import { DataRow, DataTable } from "./DataTable";
import {
  browserPushEnv,
  currentSubscription,
  deviceName,
  pushDeviceId,
  pushSupport,
  subscribeDevice,
} from "../lib/push";

const button =
  "ui-button-secondary px-4 disabled:opacity-40";

// A phone has room for a row's name and its button; the rest goes under the name.
const wide = "max-md:hidden";

function when(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleString() : "never";
}

/** The devices the console notifies. The action goes beside its own button, the children under the table. */
export function PushDevices({
  onNotify,
  refresh,
  action,
  children,
}: {
  onNotify: (msg: string) => void;
  refresh: number;
  action: ReactNode;
  children: ReactNode;
}) {
  const [load, reload] = useLoad(() => api.getPush(), [refresh], "Failed to read the push devices");
  const info = load.data;
  const [support] = useState(() => pushSupport(browserPushEnv()));
  const [thisId, setThisId] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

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
    <section>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-ui-section font-medium">Notifications</h2>
        <div className="flex flex-wrap gap-2">
          {support === "ok" && !subscribedHere && (
            <button type="button" disabled={busy || !info} onClick={() => void enable()} className={button}>
              {busy ? "Working..." : "Notify this device"}
            </button>
          )}
          {action}
        </div>
      </div>
      <div className="divide-y-2 divide-bg rounded-[2px] bg-surface">
        {support === "insecure" && (
          <div className="px-5 py-3.5 text-ui-meta text-ink-2">
            Browsers allow notifications only on HTTPS pages (or localhost). To get them on a phone, open the console over
            HTTPS: turn on HTTPS certificates for your tailnet so the lead&apos;s Tailscale node serves{" "}
            <code className="font-mono text-ink">https://hutch-&lt;machine&gt;.&lt;tailnet&gt;.ts.net/</code>, or put
            the console behind a reverse proxy with a certificate.
          </div>
        )}
        {support === "ios-install" && (
          <div className="px-5 py-3.5 text-ui-meta text-ink-2">
            On iPhone and iPad, notifications work only from the Home Screen app: tap Share, then Add to Home Screen,
            open Hutch from there, and come back to this page.
          </div>
        )}
        {support === "unsupported" && (
          <div className="px-5 py-3.5 text-ui-meta text-ink-2">
            This browser doesn&apos;t support push notifications.
          </div>
        )}
        {(error ?? (info && load.status === "error" ? load.error : null)) && (
          <div role="alert" className="px-5 py-3.5 text-ui-meta text-err">
            {error ?? (load.status === "error" ? load.error : null)}
          </div>
        )}

        <DataTable
          label="Notified devices"
          bordered={false}
          columns={[
            { header: "Device" },
            { header: "Service", className: wide },
            { header: "Last push", className: wide },
            { header: "Actions", srOnly: true, right: true },
          ]}
          loading={load.status === "loading" && !info}
          skeletonRows={1}
          empty={devices.length === 0 ? (load.status === "error" ? load.error : "No devices. One you add is told when an agent wants you or finishes, even with the console closed.") : null}
        >
          {devices.map((d) => (
            <DataRow key={d.id}>
              <Cell>
                <div className="text-ink">
                  {d.name}
                  {d.id === thisId && <span className="ml-2 text-ui-meta whitespace-nowrap text-ink-3">(this device)</span>}
                </div>
                <div className="font-mono text-ui-caption break-words text-ink-3 md:hidden">
                  <div>{d.service}</div>
                  <div>last push {when(d.last_at)}</div>
                </div>
                {d.last_error && <div className="mt-0.5 text-ui-meta break-words text-err">{d.last_error}</div>}
              </Cell>
              <Cell className={`font-mono text-ui-meta text-ink-2 ${wide}`}>{d.service}</Cell>
              <Cell className={`text-ui-meta text-ink-2 ${wide}`}>{when(d.last_at)}</Cell>
              <Cell className="text-right">
                <Button isDisabled={busy} aria-label={`Stop notifying ${d.name}`} onPress={() => void remove(d.id)} className={button}>
                  Remove
                </Button>
              </Cell>
            </DataRow>
          ))}
        </DataTable>
        {children}
      </div>
    </section>
  );
}
