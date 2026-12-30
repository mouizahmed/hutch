import { useState } from "react";
import { Button, Cell } from "react-aria-components";
import { api, errText, type APIToken, type BrowserSession, type NotifyTestResult } from "../lib/api";
import { stillNotified, tailscaleAllowed } from "../lib/access";
import { copyText } from "../lib/clipboard";
import { useLoad } from "../lib/hooks";
import { deviceName } from "../lib/push";
import { DataRow, DataTable } from "./DataTable";
import { PixelCopy as Copy, PixelPlus as Plus } from "./PixelIcons";
import { PushDevices } from "./PushDevices";

/** Everything that can get into the machine, and the devices it notifies. */
export function AccessPage({
  onCreateKey,
  onSignedOut,
  keysSeq,
  onNotify,
}: {
  onCreateKey: () => void;
  /** After signing browsers out, which may have been this one; with what the person should still know. */
  onSignedOut: (notice: string) => Promise<void>;
  /** Changes when a key was made. */
  keysSeq: number;
  onNotify: (msg: string) => void;
}) {
  return (
    <div className="w-full space-y-8">
      <h1 className="text-ui-title font-medium tracking-[-0.01em]">Access</h1>
      <Sessions onSignedOut={onSignedOut} onNotify={onNotify} />
      <APIKeys key={keysSeq} onCreateKey={onCreateKey} onNotify={onNotify} />
      <OtherWaysIn />
      <Notifications onNotify={onNotify} />
    </div>
  );
}

const rowButton = "ui-button border border-line-2 bg-bg px-4 whitespace-nowrap text-err data-hovered:border-err-line data-hovered:bg-err-bg";

function at(iso: string | undefined): string {
  return iso ? new Date(iso).toLocaleString() : "never";
}

function Sessions({ onSignedOut, onNotify }: { onSignedOut: (notice: string) => Promise<void>; onNotify: (msg: string) => void }) {
  const [load, reload] = useLoad(() => api.listSessions(), [], "Failed to load signed-in browsers");
  const sessions = load.data ?? [];

  const signOut = async (id?: string) => {
    if (!id && !window.confirm("Sign every browser out, this one too?")) return;
    try {
      // Read first: signing out may leave this browser unable to.
      const devices = id ? 0 : await api.getPush().then((p) => p.devices.length, () => 0);
      await api.endSessions(id);
      await onSignedOut(stillNotified(devices));
      void reload();
    } catch (err) {
      onNotify(errText(err, "Failed to sign out"));
    }
  };

  // A phone has room for the browser and its button; the rest goes under the name.
  const wide = "max-md:hidden";
  return (
    <section>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-ui-section font-medium">Signed-in browsers</h2>
        {sessions.length > 0 && (
          <Button onPress={() => void signOut()} className={rowButton}>
            Sign out all
          </Button>
        )}
      </div>
      <DataTable
        label="Signed-in browsers"
        columns={[
          { header: "Browser" },
          { header: "Address", className: wide },
          { header: "Signed in", className: wide },
          { header: "Last used", className: wide },
          { header: "Ends", className: wide },
          { header: "Actions", srOnly: true, right: true },
        ]}
        loading={load.status === "loading" && sessions.length === 0}
        empty={sessions.length === 0 ? (load.status === "error" ? load.error : "No browser is signed in with a link or a key.") : null}
      >
        {sessions.map((s: BrowserSession) => (
          <DataRow key={s.id}>
            <Cell>
              <div className="text-ink" title={s.user_agent}>
                {deviceName(s.user_agent)}
                {s.current && <span className="ml-2 text-ui-meta whitespace-nowrap text-ink-3">(this browser)</span>}
              </div>
              <div className="font-mono text-ui-caption break-words text-ink-3 md:hidden">
                {[s.address, `signed in ${at(s.created)}`, `last used ${at(s.last_used)}`, `ends ${at(s.expires)}`].map((line) => (
                  <div key={line}>{line}</div>
                ))}
              </div>
            </Cell>
            <Cell className={`font-mono text-ui-meta text-ink-2 ${wide}`}>{s.address}</Cell>
            <Cell className={`text-ui-meta text-ink-2 ${wide}`}>{at(s.created)}</Cell>
            <Cell className={`text-ui-meta text-ink-2 ${wide}`}>{at(s.last_used)}</Cell>
            <Cell className={`text-ui-meta text-ink-2 ${wide}`}>{at(s.expires)}</Cell>
            <Cell className="text-right">
              <Button aria-label={`Sign out ${deviceName(s.user_agent)} at ${s.address}`} onPress={() => void signOut(s.id)} className={rowButton}>
                Sign out
              </Button>
            </Cell>
          </DataRow>
        ))}
      </DataTable>
    </section>
  );
}

function APIKeys({ onCreateKey, onNotify }: { onCreateKey: () => void; onNotify: (msg: string) => void }) {
  const [load, reload] = useLoad(() => api.listTokens(), [], "Failed to load API keys");
  const tokens = load.data ?? [];
  const loading = load.status === "loading";

  const handleRevoke = async (tok: APIToken) => {
    try {
      await api.deleteToken(tok.id);
      void reload();
      onNotify(`Revoked key ${tok.name}`);
    } catch (err) {
      onNotify(errText(err, "Failed to revoke key"));
    }
  };

  // An MCP client reaches this hutchd through hutch mcp, with one of these keys.
  const apiURL = window.location.origin;
  const mcpConfig = JSON.stringify({ mcpServers: { hutch: { command: "hutch", args: ["mcp", "--url", apiURL] } } }, null, 2);

  return (
    <section>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-3">
        <h2 className="text-ui-section font-medium">API keys</h2>
        <button type="button" onClick={onCreateKey} className="inline-flex ui-button-primary items-center gap-1.5 px-4">
          <Plus className="h-4 w-4" />
          Create key
        </button>
      </div>

      <div className="mb-4 flex flex-wrap items-center justify-between gap-3 rounded-[2px] bg-surface px-5 py-2">
        <div>
          <h3 className="text-ui-section font-medium">MCP client</h3>
          <p className="mt-1 text-ui-meta text-ink-2">
            Use <code>hutch mcp --url {apiURL}</code> with <code>HUTCH_API_TOKEN</code> set in the client environment.
          </p>
        </div>
        <button
          type="button"
          onClick={() => void copyText(mcpConfig).then(() => onNotify("Copied MCP client config"),
            (err: unknown) => onNotify(errText(err, "Failed to copy MCP client config")))}
          className="inline-flex ui-button-secondary items-center gap-1.5 px-4"
        >
          <Copy className="h-4 w-4" />
          Copy MCP config
        </button>
      </div>

      <DataTable
        label="API keys"
        columns={[
          { header: "Name" },
          { header: "Scopes" },
          { header: "Boxes" },
          { header: "Profiles" },
          { header: "Last used" },
          { header: "Expires" },
          { header: "", right: true },
        ]}
        loading={tokens.length === 0 && loading}
        empty={tokens.length === 0 ? (load.status === "error" ? load.error : "No API keys created yet.") : null}
      >
        {tokens.map((tok) => (
          <DataRow key={tok.id}>
            <Cell>
              <div className="font-mono text-ui-body font-medium text-ink">{tok.name}</div>
              <div className="font-mono text-ui-caption text-ink-3">
                {tok.id} · created {new Date(tok.created).toLocaleDateString()}
              </div>
            </Cell>
            <Cell>
              <div className="flex flex-wrap gap-1">
                {tok.scopes.map((sc) => (
                  <span
                    key={sc}
                    className="rounded-[2px] border border-line-2 bg-bg px-1.5 py-0.5 font-mono text-ui-caption text-ink-2"
                  >
                    {sc}
                  </span>
                ))}
              </div>
            </Cell>
            <Cell className="font-mono text-ui-meta text-ink-2">
              {tok.boxes && tok.boxes.length > 0 ? tok.boxes.join(", ") : "all"}
            </Cell>
            <Cell className="font-mono text-ui-meta text-ink-2">
              {tok.profiles ? tok.profiles.join(", ") || "none" : "all"}
            </Cell>
            <Cell className="text-ui-meta text-ink-2">
              {tok.last_used ? new Date(tok.last_used).toLocaleString() : "never"}
            </Cell>
            <Cell className="text-ui-meta text-ink-2">
              {tok.expires ? new Date(tok.expires).toLocaleDateString() : "never"}
            </Cell>
            <Cell className="text-right">
              <button
                type="button"
                onClick={() => void handleRevoke(tok)}
                className="ui-button border border-line-2 bg-bg px-4 text-err hover:border-err-line hover:bg-err-bg"
              >
                Revoke
              </button>
            </Cell>
          </DataRow>
        ))}
      </DataTable>
      <p className="mt-3 font-mono text-ui-meta text-ink-3">
        Scopes: boxes:read · boxes:write · exec · run · events · logins · admin (admin implies all).
      </p>
    </section>
  );
}

function OtherWaysIn() {
  const [load] = useLoad(() => api.explainConfig(), [], "Failed to read api.tailscale_allow");
  const allowed = load.data && tailscaleAllowed(load.data.settings);
  return (
    <section className="rounded-[2px] bg-surface p-4 text-ui-body text-ink-2">
      <h2 className="text-ui-section font-medium text-ink">Other ways in</h2>
      <p className="mt-2">
        Tailscale:{" "}
        <span className="font-mono break-all text-ink">
          {load.status === "error" ? load.error : allowed ? allowed.join(", ") || "none" : "..."}
        </span>
      </p>
      <p className="mt-0.5 text-ui-meta">
        The logins and tags in <code className="font-mono">api.tailscale_allow</code> stay signed in. Remove them there or
        in Tailscale.
      </p>
      <p className="mt-3">
        Anyone with SSH access to the machine has full control through the <code className="font-mono text-ink">hutch</code>{" "}
        CLI and <code className="font-mono text-ink">hutch mcp</code>. Remove them on the server.
      </p>
    </section>
  );
}

function Notifications({ onNotify }: { onNotify: (msg: string) => void }) {
  const [testingNotify, setTestingNotify] = useState(false);
  const [notifyResult, setNotifyResult] = useState<NotifyTestResult | null>(null);
  const [notifyError, setNotifyError] = useState<string | null>(null);
  const [pushRefresh, setPushRefresh] = useState(0);

  const handleTestNotify = async () => {
    setTestingNotify(true);
    setNotifyError(null);
    setNotifyResult(null);
    try {
      const res = await api.testNotify();
      setNotifyResult(res);
      setPushRefresh((n) => n + 1);
      onNotify(res.ok ? "Test notification sent" : "Test notification failed; see the result below");
    } catch (err) {
      setNotifyError(errText(err, "Failed to send test notification"));
    } finally {
      setTestingNotify(false);
    }
  };

  return (
    <section className="rounded-[2px] bg-surface p-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h2 className="text-ui-section font-medium">Notifications</h2>
          <p className="mt-0.5 text-ui-body text-ink-2">
            Send a test event through <code className="font-mono text-ink">notify.command</code> from{" "}
            <code className="font-mono text-ink">user.toml</code>, when it&apos;s set, and to every device below.
          </p>
        </div>
        <button
          type="button"
          disabled={testingNotify}
          onClick={() => void handleTestNotify()}
          className="ui-button-secondary px-4 disabled:opacity-40"
        >
          {testingNotify ? "Sending..." : "Send test"}
        </button>
      </div>

      {notifyError && (
        <div className="mt-3 rounded-[2px] border border-err-line bg-err-bg px-3.5 py-2.5 text-ui-meta text-err">
          {notifyError}
        </div>
      )}

      {notifyResult && (
        <div className="mt-3 space-y-2 rounded-[2px] border border-line-2 bg-surface-2 p-3 font-mono text-ui-meta">
          {notifyResult.command ? (
            <div className={notifyResult.exit_code === 0 ? "text-ok" : "text-err"}>
              notify.command exit status: {notifyResult.exit_code}
              {notifyResult.exit_code < 0 && notifyResult.error ? ` (${notifyResult.error})` : ""}
            </div>
          ) : (
            <div className="text-ink-3">notify.command isn&apos;t set.</div>
          )}
          <div className={(notifyResult.push.errors?.length ?? 0) > 0 ? "text-err" : "text-ink"}>
            {notifyResult.push.devices > 0
              ? `Web Push: sent to ${notifyResult.push.sent} of ${notifyResult.push.devices} device(s)` +
                (notifyResult.push.dropped > 0 ? `, dropped ${notifyResult.push.dropped} expired` : "")
              : "Web Push: no device is subscribed."}
            {notifyResult.push.errors?.map((e) => (
              <div key={e} className="break-words">
                {e}
              </div>
            ))}
          </div>
          {notifyResult.stdout && (
            <div>
              <div className="text-ink-3">stdout</div>
              <pre className="mt-0.5 whitespace-pre-wrap break-words text-ink">{notifyResult.stdout}</pre>
            </div>
          )}
          {notifyResult.stderr && (
            <div>
              <div className="text-ink-3">stderr</div>
              <pre className="mt-0.5 whitespace-pre-wrap break-words text-err">{notifyResult.stderr}</pre>
            </div>
          )}
          {notifyResult.command && !notifyResult.stdout && !notifyResult.stderr && (
            <div className="text-ink-3">(no output)</div>
          )}
        </div>
      )}

      <PushDevices onNotify={onNotify} refresh={pushRefresh} />
    </section>
  );
}
