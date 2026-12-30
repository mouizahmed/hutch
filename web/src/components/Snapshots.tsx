import { useEffect, useState } from "react";
import { Button, Cell } from "react-aria-components";
import { api, type Box, type Environment, type Snapshot } from "../lib/api";
import { useEnvironmentName } from "../lib/environmentNames";
import { useBackground, useDialog } from "../lib/dialogs";
import type { Message } from "../lib/toasts";
import { useLoad } from "../lib/hooks";
import { filterSnapshots, NONE, snapshotSize } from "../lib/snapshots";
import { ActionButton, RemoveButton } from "./Buttons";
import { DataRow, DataTable } from "./DataTable";
import { SearchInput, useFilter } from "./Filter";
import { DeleteModal, ModalFrame } from "./Modals";
import { PixelTrash as Trash } from "./PixelIcons";
import { DeleteManyModal, SelectionBar, type Target, useSelection } from "./Selection";

/** Every snapshot, loading until ready: signed in, that is. */
export function useSnapshots(ready: boolean, refreshSeq: number) {
  return useLoad(() => (ready ? api.listSnapshots() : new Promise<Snapshot[]>(() => {})), [ready, refreshSeq], "Failed to load snapshots");
}

export type Snapshots = ReturnType<typeof useSnapshots>;

const snapshotURL = (name: string) => `/v1/snapshots/${encodeURIComponent(name)}`;

export function SnapshotTable({
  load: [load, reload],
  environment,
  typed = "",
  showEnvironment = false,
  bordered = true,
  onNewBox,
  onNotify,
}: {
  load: Snapshots;
  /** The environment filter: "" is all. */
  environment: string;
  /** What's searched for. */
  typed?: string;
  showEnvironment?: boolean;
  bordered?: boolean;
  onNewBox: (snapshot: string) => void;
  onNotify: (msg: string) => void;
}) {
  const environmentName = useEnvironmentName();
  const { value: deleting, key: deletingKey, show: setDeleting, close: closeDelete } = useDialog<Snapshot>();
  // One deleted from the CLI sends no event.
  useEffect(() => void reload(), [reload]);
  const shown = filterSnapshots(load.data ?? [], environment, typed);
  const { picked, rows, clear } = useSelection(shown.map((s) => s.name));
  const { value: deletingMany, key: deletingManyKey, show: setDeletingMany, close: closeDeleteMany } = useDialog<Target[]>();
  return (
    <>
      {load.status === "error" && <div role="alert" className="px-5 py-3 text-ui-body text-err">{load.error}</div>}
      <DataTable
        label="Snapshots"
        columns={[
          { header: "Name" },
          ...(showEnvironment ? [{ header: "Environment" }] : []),
          { header: "Saved from" },
          { header: "Created" },
          { header: "Size" },
          { header: "Actions", srOnly: true },
        ]}
        selection={rows}
        bordered={bordered}
        loading={!load.data && load.status === "loading"}
        skeletonRowHeightClass="h-7"
        empty={
          shown.length > 0
            ? null
            : showEnvironment && load.data?.length
              ? "No snapshots match."
              : `No saved snapshots. Save one from a box's page.${showEnvironment ? " Template versions are on each environment's page." : ""}`
        }
      >
        {shown.map((s) => (
          <DataRow key={s.name} id={s.name} textValue={s.name} className="font-mono text-ui-meta whitespace-nowrap text-ink-2">
            <Cell className="max-w-[44vw] truncate font-medium text-ink sm:max-w-none">
              <span title={s.name}>{s.name}</span>
            </Cell>
            {showEnvironment && <Cell>{s.environment ? environmentName(s.environment) : "—"}</Cell>}
            <Cell>{s.box || "—"}</Cell>
            <Cell>{new Date(s.created).toLocaleString(undefined, { day: "numeric", month: "short", hour: "2-digit", minute: "2-digit" })}</Cell>
            <Cell>{snapshotSize(s.size_bytes)}</Cell>
            <Cell className="py-2! text-right">
              <span className="inline-flex items-center gap-2">
                <Button className="ui-button-secondary px-3 font-sans" onPress={() => onNewBox(s.name)}>
                  New box
                </Button>
                <RemoveButton label={`Delete snapshot ${s.name}`} onClick={() => setDeleting(s)} />
              </span>
            </Cell>
          </DataRow>
        ))}
      </DataTable>
      <SelectionBar picked={picked.length} onClear={clear}>
        <ActionButton icon={<Trash />} danger onClick={() => setDeletingMany(picked.map((name) => ({ name, path: snapshotURL(name) })))}>
          Delete
        </ActionButton>
      </SelectionBar>
      {deletingMany && <DeleteManyModal key={deletingManyKey} targets={deletingMany} one="snapshot" many="snapshots" onClose={closeDeleteMany} onDone={() => void reload()} />}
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
  return <DeleteModal name={name} path={snapshotURL(name)} onDeleted={onDeleted} onClose={onClose} />;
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
  loaded,
  load,
  environments,
  onNewBox,
  onNotify,
}: {
  /** The environments have. */
  loaded: boolean;
  load: Snapshots;
  environments: Environment[];
  onNewBox: (snapshot: string) => void;
  onNotify: (msg: string) => void;
}) {
  const [typed, setTyped] = useState("");
  const [environment, environmentSelect] = useFilter("All environments", [
    ...environments.map((e) => ({ value: e.id, label: e.slug })),
    { value: NONE, label: "No environment" },
  ], !loaded);
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center justify-between gap-4">
        <h1 className="text-ui-title font-medium tracking-[-0.01em]">Snapshots</h1>
        <div className="grid grid-cols-2 gap-2 max-sm:w-full lg:flex">
          <SearchInput label="Search snapshots" value={typed} onChange={setTyped} />
          {environmentSelect}
        </div>
      </div>
      <SnapshotTable load={load} environment={environment} typed={typed} showEnvironment onNewBox={onNewBox} onNotify={onNotify} />
    </div>
  );
}
