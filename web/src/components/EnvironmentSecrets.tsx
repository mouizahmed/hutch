import { useState } from "react";
import { api, errText, type EnvironmentSecretFile } from "../lib/api";
import { RemoveButton } from "./Buttons";
import { ModalFrame } from "./Modals";
import { PixelPlus as Plus } from "./PixelIcons";

/** Shown where a secret is added to an isolated environment. */
export function IsolatedSecretWarning() {
  return <p className="text-ui-meta text-warn">This environment is isolated, but the code in its boxes can read this file. Don&apos;t add anything you wouldn&apos;t give that code.</p>;
}

/** The environment's sealed files. Their contents never come back to the browser. */
export function SecretsCard({
  environmentId,
  isolated,
  files,
  onChanged,
  onNotify,
}: {
  environmentId: string;
  isolated: boolean;
  files: EnvironmentSecretFile[];
  onChanged: () => Promise<void>;
  onNotify: (msg: string) => void;
}) {
  const [adding, setAdding] = useState(false);

  const remove = async (path: string) => {
    if (!window.confirm(`Remove secret ${path}?`)) return;
    try {
      await api.deleteEnvironmentSecret(environmentId, path);
      onNotify(`Removed secret ${path}`);
      await onChanged();
    } catch (e) {
      onNotify(errText(e));
    }
  };

  return (
    <div className="rounded-[2px] bg-surface">
      <div className="ui-card-header">
        <div>
          <h2 className="text-ui-section font-medium text-ink">Secrets</h2>
          <p className="mt-0.5 text-ui-meta text-ink-3">Sealed files written into /workspace by template builds.</p>
        </div>
        <button type="button" onClick={() => setAdding(true)} className="inline-flex ui-button-secondary items-center gap-1.5 px-3.5">
          <Plus className="h-4 w-4" />
          Add file
        </button>
      </div>
      {files.length === 0 ? (
        <div className="px-5 py-4 text-ui-body text-ink-3">No secrets yet.</div>
      ) : (
        <div className="divide-y-2 divide-bg">
          {files.map((f) => (
            <div key={f.path} className="flex items-center gap-3 px-5 py-1.5">
              <span className="min-w-0 truncate font-mono text-ui-body text-ink">{f.path}</span>
              <span className="mr-auto font-mono text-ui-meta text-ink-3">0{(f.mode ?? 0o600).toString(8)}</span>
              <RemoveButton label={`Remove secret ${f.path}`} onClick={() => void remove(f.path)} />
            </div>
          ))}
        </div>
      )}
      {adding && (
        <AddSecretModal
          environmentId={environmentId}
          isolated={isolated}
          onClose={() => setAdding(false)}
          onAdded={(path) => {
            onNotify(`Sealed secret ${path}`);
            return onChanged();
          }}
        />
      )}
    </div>
  );
}

function AddSecretModal({
  environmentId,
  isolated,
  onClose,
  onAdded,
}: {
  environmentId: string;
  isolated: boolean;
  onClose: () => void;
  onAdded: (path: string) => Promise<void>;
}) {
  const [path, setPath] = useState(".env");
  const [mode, setMode] = useState("0600");
  const [text, setText] = useState("");
  // An uploaded file, sent as it is in place of the text.
  const [upload, setUpload] = useState<{ base64: string; size: number } | null>(null);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const pick = (file: File) => {
    if (!path || path === ".env") setPath(file.name);
    const reader = new FileReader();
    reader.onload = () => {
      // A data URL: what's after the comma is the file in base64.
      if (typeof reader.result === "string") setUpload({ base64: reader.result.slice(reader.result.indexOf(",") + 1), size: file.size });
    };
    reader.readAsDataURL(file);
  };

  const save = async (e: React.SyntheticEvent) => {
    e.preventDefault();
    setSaving(true);
    setError(null);
    try {
      await api.upsertEnvironmentSecret({
        environment: environmentId,
        path: path.trim(),
        mode: parseInt(mode, 8) || 0o600,
        ...(upload ? { data_base64: upload.base64 } : { text }),
      });
      onClose();
      await onAdded(path.trim());
    } catch (err) {
      setError(errText(err));
      setSaving(false);
    }
  };

  return (
    <ModalFrame title="Add secret file" onClose={onClose}>
      <form onSubmit={(e) => void save(e)} className="space-y-3">
        <div className="grid grid-cols-[1fr_auto] gap-2">
          <label className="block">
            <span className="mb-1 block text-ui-meta text-ink-3">Path in /workspace</span>
            <input type="text" value={path} onChange={(e) => setPath(e.target.value)} className="ui-input w-full" />
          </label>
          <label className="block">
            <span className="mb-1 block text-ui-meta text-ink-3">Mode</span>
            <input type="text" value={mode} onChange={(e) => setMode(e.target.value)} className="ui-input w-24" />
          </label>
        </div>
        {upload ? (
          <div className="flex items-center justify-between rounded-[2px] border border-line-2 px-3 py-2.5 font-mono text-ui-meta text-ink-2">
            Uploaded file, {upload.size} bytes
            <button type="button" onClick={() => setUpload(null)} className="text-err hover:underline">
              Clear
            </button>
          </div>
        ) : (
          <textarea
            rows={6}
            aria-label="Content"
            spellCheck={false}
            value={text}
            onChange={(e) => setText(e.target.value)}
            placeholder={"DATABASE_URL=...\nSTRIPE_SECRET=..."}
            className="ui-textarea block w-full"
          />
        )}
        {isolated && <IsolatedSecretWarning />}
        {error && <p role="alert" className="text-ui-meta text-err">{error}</p>}
        <div className="flex items-center justify-end gap-2">
          <label className="mr-auto cursor-pointer text-ui-meta text-ink-2 underline underline-offset-4 hover:text-ink">
            Upload a file
            <input
              type="file"
              className="hidden"
              onChange={(e) => {
                const f = e.target.files?.[0];
                if (f) pick(f);
              }}
            />
          </label>
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={saving || !path.trim() || (!upload && !text)} className="ui-button-primary border border-cta px-4 disabled:opacity-45">
            {saving ? "Sealing..." : "Seal file"}
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
