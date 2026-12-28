import { useState } from "react";
import { api, type Box, type Environment, type Snapshot } from "../lib/api";
import { useEnvironmentName } from "../lib/environmentNames";
import { useBackground, useDialog } from "../lib/dialogs";
import type { Message } from "../lib/toasts";
import { useLoad } from "../lib/hooks";
import { filterSnapshots, NONE, snapshotSize } from "../lib/snapshots";
import { RemoveButton } from "./Buttons";
import { DataTable } from "./DataTable";
import { useFilter } from "./Filter";
import { DeleteModal, ModalFrame } from "./Modals";

export function useSnapshots(environment?: string, refreshSeq?: number) {
  return useLoad(() => api.listSnapshots(environment), [environment, refreshSeq], "Failed to load snapshots");
}

export function SnapshotTable({
  load: [load, reload],
  environment,
  showEnvironment = false,
  bordered = true,
  onNewBox,
  onNotify,
}: {
  load: ReturnType<typeof useSnapshots>;
  /** The environment filter: "" is all. */
  environment?: string;
  showEnvironment?: boolean;
  bordered?: boolean;
  onNewBox: (snapshot: string) => void;
  onNotify: (msg: string) => void;
}) {
  const environmentName = useEnvironmentName();
  const { value: deleting, key: deletingKey, show: setDeleting, close: closeDelete } = useDialog<Snapshot>();
  const shown = filterSnapshots(load.data ?? [], environment ?? "");
  return (
    <>
      {load.status === "error" && <div role="alert" className="px-5 py-3 text-ui-body text-err">{load.error}</div>}
      <DataTable
        columns={[
          { header: "Name" },
          ...(showEnvironment ? [{ header: "Environment" }] : []),
          { header: "Saved from" },
          { header: "Created" },
          { header: "Size" },
          { header: "Actions", srOnly: true },
        ]}
        bordered={bordered}
        loading={!load.data && load.status === "loading"}
        empty={shown.length === 0 ? `No saved snapshots. Save one from a box's page.${showEnvironment ? " Template versions are on each environment's page." : ""}` : null}
      >
        {shown.map((s) => (
          <tr key={s.name} className="font-mono text-ui-meta whitespace-nowrap text-ink-2 hover:bg-surface-2">
            <td className="max-w-[44vw] truncate font-medium text-ink sm:max-w-none" title={s.name}>
              {s.name}
            </td>
            {showEnvironment && <td>{s.environment ? environmentName(s.environment) : "—"}</td>}
            <td>{s.box || "—"}</td>
            <td>{new Date(s.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}</td>
            <td>{snapshotSize(s.size_bytes)}</td>
            <td className="py-2! text-right">
              <span className="inline-flex items-center gap-2">
                <button type="button" className="ui-button-secondary px-3 font-sans" onClick={() => onNewBox(s.name)}>
                  New box
                </button>
                <RemoveButton label={`Delete snapshot ${s.name}`} onClick={() => setDeleting(s)} />
              </span>
            </td>
          </tr>
        ))}
      </DataTable>
      {deleting && (
        <DeleteSnapshotModal
          key={deletingKey}
          snapshot={deleting}
          onClose={closeDelete}
          onDeleted={() => {
            onNotify(`Deleted snapshot ${deleting.name}`);
            void reload();
          }}
        />
      )}
    </>
  );
}

function DeleteSnapshotModal({ snapshot, onClose, onDeleted }: { snapshot: Snapshot; onClose: () => void; onDeleted: () => void }) {
  const { name } = snapshot;
  return <DeleteModal name={name} path={`/v1/snapshots/${encodeURIComponent(name)}`} onDeleted={onDeleted} onClose={onClose} />;
}

export function SaveSnapshotModal({ box, onClose, onSaved }: { box: Box; onClose: () => void; onSaved: (snapshot: Snapshot) => Message }) {
  const [name, setName] = useState("");
  const { hidden, error, run } = useBackground(onClose);

  const submit = (event: React.SubmitEvent) => {
    event.preventDefault();
    const as = name.trim();
    void run(`Saving snapshot ${as}...`, `Saving snapshot ${as} failed`, async () => onSaved(await api.saveSnapshot(box.id, as)));
  };

  if (hidden) return null;
  return (
    <ModalFrame title={`Save snapshot of ${box.id}`} footerHint="POST /v1/snapshots" onClose={onClose}>
      <form onSubmit={submit} className="space-y-4">
        {error && <div role="alert" className="rounded-[2px] border border-err-line bg-err-bg px-3 py-2 text-ui-meta text-err">{error}</div>}
        <label className="block">
          <span className="mb-1.5 block text-ui-meta font-medium text-ink-2">Snapshot name</span>
          <input type="text" required autoFocus value={name} onChange={(e) => setName(e.target.value)} placeholder="before-upgrade" className="ui-input w-full" />
        </label>
        <p className="text-ui-meta text-ink-3">
          Keeps the box&apos;s disk{box.state === "running" ? " and memory as they are now; it runs on" : " as it is; it stays asleep"}. New boxes can start from
          it until you delete it.
        </p>
        <div className="flex justify-end gap-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={!name.trim()} className="ui-button-primary px-4 disabled:opacity-45">
            Save snapshot
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}

export function SnapshotsPage({
  environments,
  refreshSeq,
  onNewBox,
  onNotify,
}: {
  environments: Environment[];
  refreshSeq: number;
  onNewBox: (snapshot: string) => void;
  onNotify: (msg: string) => void;
}) {
  const load = useSnapshots(undefined, refreshSeq);
  const all = load[0].data ?? [];
  const [environment, environmentSelect] = useFilter("All environments", [
    ...environments.filter((e) => all.some((s) => s.environment === e.id)).map((e) => ({ value: e.id, label: e.slug })),
    ...(all.some((s) => !s.environment) ? [{ value: NONE, label: "None" }] : []),
  ]);
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <h1 className="text-ui-title font-medium tracking-[-0.01em]">Snapshots</h1>
        {environmentSelect}
      </div>
      <SnapshotTable load={load} environment={environment} showEnvironment onNewBox={onNewBox} onNotify={onNotify} />
    </div>
  );
}
