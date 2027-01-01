import { useState } from "react";
import { Cell } from "react-aria-components";
import { api, type Box, type Thread } from "../lib/api";
import { useEnvironments } from "../lib/environmentNames";
import { useDialog } from "../lib/dialogs";
import { olderConfig } from "../lib/environments";
import type { BoxToCome } from "../lib/fleet";
import { boxStateDot, count, keptAwake } from "../lib/states";
import { ActionButton } from "./Buttons";
import { DataRow, DataTable } from "./DataTable";
import { SearchInput, useFilter } from "./Filter";
import { LineCounts } from "./LineCounts";
import { Spinner } from "./Loading";
import {
  AgentIcon,
  PixelMoon as Moon,
  PixelPlay as Play,
  PixelPlus as Plus,
  PixelTerminal as Terminal,
  PixelTrash as Trash,
} from "./PixelIcons";
import { DeleteManyModal, forEach, SelectionBar, type Target, useSelection } from "./Selection";

type Group = "needs" | "running" | "asleep";

const GROUPS: { value: Group; label: string }[] = [
  { value: "needs", label: "Needs you" },
  { value: "running", label: "Running" },
  { value: "asleep", label: "Asleep" },
];

/** waiting: an agent is waiting on you; unread: it finished and you haven't looked. */
const needsYou = (t: Thread) => t.state === "waiting" || !!t.unread;

const broken = (b: Box) => b.state === "failed" || b.state === "crashed";

function groupOf(b: Box): Group {
  if (broken(b) || b.threads?.some(needsYou)) return "needs";
  return b.state === "running" ? "running" : "asleep";
}

const NONE = "-";
const FROM_SM = "max-sm:hidden";
const FROM_LG = "max-lg:hidden";

export function BoxesPage({
  loaded,
  boxes,
  toCome,
  onOpen,
  onNew,
  onRunOnce,
  onChanged,
}: {
  loaded: boolean;
  boxes: Box[];
  toCome: BoxToCome[];
  onOpen: (id: string) => void;
  onNew: () => void;
  onRunOnce: () => void;
  /** Several boxes were put to sleep, woken or deleted. */
  onChanged: () => void;
}) {
  const environments = useEnvironments();
  const [typed, setTyped] = useState("");
  const slug = (b: Box) => environments.get(b.environment ?? "")?.slug ?? b.environment ?? "";
  const [environment, environmentSelect] = useFilter("All environments", [
    ...[...new Set([...[...environments.values()].map((e) => e.slug), ...boxes.map(slug).filter(Boolean)])].sort((a, b) => a.localeCompare(b)).map((e) => ({ value: e, label: e })),
    ...(boxes.some((b) => !b.environment) ? [{ value: NONE, label: "No environment" }] : []),
  ], !loaded);
  const [group, groupSelect] = useFilter("Any state", GROUPS);
  const profiles = new Set(boxes.map((b) => b.profile)).size > 1;
  const machines = boxes.some((b) => b.machine);
  const q = typed.trim().toLowerCase();
  const filtered = !!(q || environment || group);
  const shown = GROUPS.flatMap(({ value }) => boxes.filter((b) => groupOf(b) === value)).filter(
    (b) =>
      (!q || [b.id, b.branch, b.machine, slug(b)].some((v) => v?.toLowerCase().includes(q))) &&
      (!environment || (slug(b) || NONE) === environment) &&
      (!group || groupOf(b) === group),
  );
  const selection = useSelection(shown.filter((b) => !b.creating).map((b) => b.id));
  const picked = shown.filter((b) => selection.picked.includes(b.id)).map((b) => ({ ...b, name: b.id, path: `/v1/boxes/${encodeURIComponent(b.id)}` }));
  const awake = picked.filter((b) => b.state === "running");
  const asleep = picked.filter((b) => b.state === "asleep" || b.state === "archived");
  const { value: deleting, key: deletingKey, show: setDeleting, close: closeDelete } = useDialog<Target[]>();
  const act = (doing: string, done: string, targets: typeof picked, work: (id: string) => Promise<Box>) => {
    selection.clear();
    void forEach(targets, doing, done, (b) => work(b.id)).then(onChanged);
  };
  const boxCount = (list: unknown[]) => count(list.length, "box", "boxes");
  const columns = [
    { header: "Box" },
    { header: "Activity" },
    { header: "Environment", className: FROM_SM },
    { header: "Changes", className: FROM_LG },
    ...(profiles ? [{ header: "Profile", className: FROM_LG }] : []),
    ...(machines ? [{ header: "Machine", className: FROM_LG }] : []),
    { header: "Size", className: FROM_SM },
  ];
  return (
    <div className="w-full">
      <div className="mb-6 flex flex-wrap items-center gap-x-2 gap-y-4">
        <h1 className="mr-auto text-ui-title font-medium tracking-[-0.01em]">Boxes</h1>
        <div className="order-last grid w-full grid-cols-2 gap-2 lg:flex xl:order-none xl:w-auto max-lg:[&>:first-child:nth-last-child(odd)]:col-span-2">
          <SearchInput label="Search boxes" value={typed} onChange={setTyped} />
          {environmentSelect}
          {groupSelect}
        </div>
        <button type="button" onClick={onRunOnce} className="ui-button-secondary px-4">
          Run once
        </button>
        <button type="button" onClick={onNew} className="inline-flex ui-button-primary items-center gap-2 border border-cta px-4">
          <Plus className="h-4 w-4" />
          New box
        </button>
      </div>

      <DataTable
        label="Boxes"
        columns={columns}
        selection={selection.rows}
        loading={!loaded}
        empty={
          shown.length > 0 || (toCome.length > 0 && !filtered) ? null : filtered ? (
            "No boxes match."
          ) : (
            <>
              No boxes yet.{" "}
              <button type="button" onClick={onNew} className="text-ink underline underline-offset-4">
                Make one
              </button>
            </>
          )
        }
      >
        {!filtered &&
          toCome.map(({ op, name, waiting }) => (
            <DataRow key={op} isDisabled className="font-mono whitespace-nowrap">
              <Cell className="font-medium text-ink">{name || "New box"}</Cell>
              <Cell colSpan={columns.length - 1} className="text-ink-2">
                <span className="inline-flex items-center gap-2">
                  <Spinner className="text-accent" />
                  {waiting || "creating"}
                </span>
              </Cell>
            </DataRow>
          ))}
        {shown.map((b) => (
          <DataRow key={b.id} id={b.id} textValue={b.id} isDisabled={!!b.creating} onAction={() => onOpen(b.id)} className="font-mono whitespace-nowrap text-ink-2">
            <Cell>
              <div className="flex items-center gap-2.5">
                <span className={`h-2 w-2 shrink-0 rounded-full ${boxStateDot(b.state)}`} aria-hidden />
                <span className="max-w-[260px] truncate font-medium text-ink max-sm:max-w-[150px]">{b.id}</span>
              </div>
              <div className="mt-0.5 max-w-[320px] truncate pl-4.5 text-ui-meta text-ink-3 max-sm:max-w-[150px]">{b.branch || "no branch"}</div>
              {b.keep_awake && <div className="pl-4.5 text-ui-meta text-ink-2">{keptAwake(b.keep_awake)}</div>}
            </Cell>
            <Cell>
              <Activity box={b} />
            </Cell>
            <Cell className={FROM_SM}>
              {slug(b) || "—"}
              {olderConfig(b, environments.get(b.environment ?? "")) && <span className="ml-2 text-ui-meta text-warn">older config</span>}
            </Cell>
            <Cell className={FROM_LG}>
              <Changes box={b} />
            </Cell>
            {profiles && <Cell className={FROM_LG}>{b.profile || "—"}</Cell>}
            {machines && <Cell className={FROM_LG}>{b.machine || "—"}</Cell>}
            <Cell className={FROM_SM}>
              {b.vcpus} vCPU, {Math.round(b.mem_mib / 1024)} GB
            </Cell>
          </DataRow>
        ))}
      </DataTable>

      <SelectionBar picked={picked.length} onClear={selection.clear}>
        <ActionButton icon={<Play />} disabled={asleep.length === 0} onClick={() => act(`Waking ${boxCount(asleep)}`, `Woke ${boxCount(asleep)}`, asleep, (id) => api.wakeBox(id))}>
          Wake
        </ActionButton>
        <ActionButton
          icon={<Moon />}
          disabled={awake.length === 0}
          onClick={() => act(`Putting ${boxCount(awake)} to sleep`, `Put ${boxCount(awake)} to sleep`, awake, (id) => api.sleepBox(id))}
        >
          Sleep
        </ActionButton>
        <ActionButton icon={<Trash />} danger onClick={() => setDeleting(picked)}>
          Delete
        </ActionButton>
      </SelectionBar>
      {deleting && <DeleteManyModal key={deletingKey} targets={deleting} one="box" many="boxes" onClose={closeDelete} onDone={onChanged} />}
    </div>
  );
}

/** The work in a box that would go with it: uncommitted files with their lines, and commits not pushed. */
function Changes({ box: b }: { box: Box }) {
  if (!b.changes && !b.unpushed) return "—";
  return (
    <>
      {!!b.changes && count(b.changes, "file")}
      <LineCounts added={b.added} removed={b.removed} />
      {!!b.changes && !!b.unpushed && ", "}
      {!!b.unpushed && `${b.unpushed} unpushed`}
    </>
  );
}

/** What a box is doing, or wants: the one thing that matters most, and how many threads more. */
function Activity({ box: b }: { box: Box }) {
  if (b.creating) {
    return (
      <span className="inline-flex items-center gap-2">
        <Spinner className="text-accent" />
        creating
      </span>
    );
  }
  if (broken(b)) return <span className="text-err">{b.state}</span>;
  const threads = b.threads ?? [];
  const busy = (t: Thread) => t.state === "working" || t.state === "verifying";
  const first = threads.find((t) => t.state === "waiting") ?? threads.find(needsYou) ?? threads.find(busy);
  return (
    <div>
      {first ? (
        <div className="flex items-center gap-2">
          {first.agent ? <AgentIcon agent={first.agent} className="h-5 w-5 shrink-0" /> : <Terminal className="h-5 w-5 shrink-0" />}
          <span className={needsYou(first) ? "font-medium text-accent-ink" : ""}>
            {first.state === "waiting" ? "waiting on you" : first.unread ? "finished" : first.state}
          </span>
          <span className="max-w-[220px] truncate text-ui-meta text-ink-3 max-sm:hidden">
            #{first.n} {first.title || first.agent || "shell"}
          </span>
          {threads.length > 1 && <span className="text-ui-meta text-ink-3">+{threads.length - 1}</span>}
        </div>
      ) : (
        <span className="text-ink-3">{b.state === "running" ? "idle" : b.state}</span>
      )}
      {!!b.warnings?.length && <div className="text-ui-meta text-warn">has problems</div>}
    </div>
  );
}
