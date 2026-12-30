import { type ReactNode, useState } from "react";
import { type Key, type TableProps, Toolbar } from "react-aria-components";
import { api, errText } from "../lib/api";
import { useLoad } from "../lib/hooks";
import { count } from "../lib/states";
import { toasts } from "../lib/toasts";
import { IconButton } from "./Buttons";
import { SkeletonText } from "./Loading";
import { ModalFrame } from "./Modals";
import { PixelClose as Close } from "./PixelIcons";

export type RowSelection = Pick<TableProps, "selectedKeys" | "onSelectionChange">;

/** The rows picked in a table, out of the ids it can pick: one that's filtered out or gone isn't picked. */
export function useSelection(ids: string[]) {
  const [ticked, setTicked] = useState<ReadonlySet<Key>>(new Set());
  const picked = ids.filter((id) => ticked.has(id));
  const rows: RowSelection = {
    selectedKeys: picked,
    // "all" is the rows there are now, not ones that come later.
    onSelectionChange: (keys) => setTicked(keys === "all" ? new Set(ids) : keys),
  };
  return { picked, rows, clear: () => setTicked(new Set()) };
}

/** What can be done with the picked rows, over the bottom of the page so the table doesn't move. */
export function SelectionBar({ picked, onClear, children }: { picked: number; onClear: () => void; children: ReactNode }) {
  if (picked === 0) return null;
  return (
    <>
      {/* Room to scroll the last rows clear of the bar. */}
      <div className="h-20" aria-hidden />
      <div id="selection-bar" className="fixed bottom-5 left-1/2 z-40 w-max max-w-[calc(100vw-32px)] -translate-x-1/2 overflow-x-auto rounded-[2px] border border-line-strong bg-surface">
        <Toolbar aria-label="Selected rows" className="flex items-center p-1">
          <span role="status" className="px-3 font-mono text-ui-meta whitespace-nowrap text-ink-2">
            {picked} selected
          </span>
          {children}
          <IconButton icon={<Close />} label="Clear selection" onClick={onClear} />
        </Toolbar>
      </div>
    </>
  );
}

/** One of the things a bulk action works on. */
export interface Target {
  name: string;
  path: string;
}

/** Does work to each in turn, with one toast for all of it, which names those that failed. */
export async function forEach<T extends { name: string }>(targets: T[], doing: string, done: string, work: (target: T) => Promise<unknown>) {
  const running = toasts.add({ text: `${doing}...`, running: true });
  const failed: string[] = [];
  for (const target of targets) {
    try {
      await work(target);
    } catch (e) {
      failed.push(`${target.name}: ${errText(e)}`);
    }
  }
  toasts.close(running);
  if (failed.length > 0) toasts.add({ text: `${doing} failed for ${failed.length} of ${targets.length}. ${failed.join(" ")}` });
  else toasts.add({ text: done }, { timeout: 5000 });
}

/** Deletes several at once: says what each loses, and leaves out those that can't be deleted. */
export function DeleteManyModal({ targets, one, many, onClose, onDone }: { targets: Target[]; one: string; many: string; onClose: () => void; onDone: () => void }) {
  // The rows picked when it opened: the page's own go on changing.
  const [asked] = useState(targets);
  const [load] = useLoad(() => Promise.all(asked.map(async (t) => ({ ...t, plan: await api.previewDelete(t.path) }))), [], "Failed to preview deletion");
  const [typed, setTyped] = useState("");
  const plans = load.data ?? [];
  const going = plans.filter((t) => !t.plan.blocked);
  const what = count(going.length, one, many);
  const confirmed = going.length > 0 && typed.trim() === what;
  return (
    <ModalFrame title={`Delete ${count(asked.length, one, many)} permanently`} onClose={onClose}>
      <form
        className="space-y-4"
        onSubmit={(e) => {
          e.preventDefault();
          if (!confirmed) return;
          onClose();
          void forEach(going, `Deleting ${what}`, `Deleted ${what}`, (t) => api.delete(t.path, t.plan.lost)).then(onDone);
        }}
      >
        {load.status === "loading" && (
          <ul aria-label="Checking what will be deleted" className="max-h-[40vh] divide-y-2 divide-bg overflow-y-auto rounded-[2px] border border-err-line bg-err-bg text-ui-meta break-words">
            {asked.map(({ name }) => (
              <li key={name} className="space-y-2 px-3.5 py-2.5">
                <p className="font-mono text-ink">{name}</p>
                <SkeletonText lines={1} className="pb-1" />
              </li>
            ))}
          </ul>
        )}
        {load.status === "error" && <p role="alert" className="text-ui-meta text-err">{load.error}</p>}
        {plans.length > 0 && (
          <ul className="max-h-[40vh] divide-y-2 divide-bg overflow-y-auto rounded-[2px] border border-err-line bg-err-bg text-ui-meta break-words">
            {plans.map(({ name, plan }) => (
              <li key={name} className="space-y-1 px-3.5 py-2.5">
                <p className="font-mono text-ink">{name}</p>
                {plan.blocked ? (
                  <p className="text-ink-2">Stays: {plan.blocked}</p>
                ) : (
                  <>
                    {plan.goes.map((line) => <p key={line} className="text-ink-2">{line}</p>)}
                    {plan.lost.map((line) => <p key={line} className="font-medium text-err">{line}</p>)}
                  </>
                )}
              </li>
            ))}
          </ul>
        )}
        {going.length > 0 && (
          <label className="block">
            <span className="mb-1.5 block text-ui-meta text-ink-2">
              Type to confirm: <span className="font-mono text-ink">{what}</span>
            </span>
            <input type="text" autoFocus value={typed} onChange={(e) => setTyped(e.target.value)} placeholder={what} className="ui-input w-full" />
          </label>
        )}
        <div className="flex justify-end gap-2 pt-2">
          <button type="button" onClick={onClose} className="ui-button-secondary px-4">
            Cancel
          </button>
          <button type="submit" disabled={!confirmed} className="ui-button border border-err-line bg-err px-4 text-white disabled:opacity-40">
            Delete permanently
          </button>
        </div>
      </form>
    </ModalFrame>
  );
}
